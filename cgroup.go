package clistat

import (
	"bufio"
	"bytes"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/afero"
	"golang.org/x/xerrors"
	"tailscale.com/types/ptr"
)

// Paths for cgroup
const (
	cgroupRootPath = "/sys/fs/cgroup"

	// Contains a path to the cgroup
	procSelfCgroup = "/proc/self/cgroup"
)

const (
	// 0x63677270 (ascii for 'cgrp') is the magic number for identifying a cgroup v2
	// filesystem.
	// Ref: https://docs.kernel.org/6.17/admin-guide/cgroup-v2.html#mounting
	cgroupV2MagicNumber = 0x63677270
)

var errNotContainerized = errors.New("not containerized")

type cgroupStatter interface {
	cpuCounters() ([]cpuCounter, error)
	memory(p Prefix) (*Result, error)
}

// cpuCounter is a cumulative CPU usage counter paired with the quota that
// applies to it.
type cpuCounter struct {
	// total is the quota in cores. A value <= 0 means no quota.
	total float64
	// used returns the cumulative CPU time used.
	used func() (time.Duration, error)
}

// cpuSample is a reading of a cpuCounter and the time it was taken.
type cpuSample struct {
	used time.Duration
	at   time.Time
}

func (s *Statter) sampleCPU(c cpuCounter) (cpuSample, error) {
	used, err := c.used()
	if err != nil {
		return cpuSample{}, xerrors.Errorf("get cgroup CPU usage: %w", err)
	}
	return cpuSample{used: used, at: s.now()}, nil
}

func (s *Statter) getCgroupStatter() (cgroupStatter, error) {
	isContainerized, err := s.IsContainerized()
	if err != nil {
		return nil, err
	}
	if !isContainerized {
		return nil, errNotContainerized
	}

	if s.isCgroupV2() {
		cgroupPath, err := currentProcCgroup(s.fs)
		if err != nil {
			return nil, xerrors.Errorf("get current cgroup: %w", err)
		}

		st, err := newCgroupV2Statter(s.fs, cgroupPath, 1)
		if err != nil {
			return nil, err
		}

		st.namespaced, err = afero.Exists(s.fs, sysCgroupType)
		if err != nil {
			return nil, xerrors.Errorf("check file exists %s: %w", sysCgroupType, err)
		}

		return st, nil
	}

	return &cgroupV1Statter{fs: s.fs}, nil
}

// ContainerCPU returns the CPU usage of the container cgroup.
// This is calculated as difference of two samples of the
// CPU usage of the container cgroup, divided by the time that
// passed between them.
// The total is read from the relevant path in /sys/fs/cgroup.
// On cgroup v2, if /sys/fs/cgroup is the root of the container's cgroup
// namespace, usage of the whole container is read there, and the total is
// the smaller of its quota and that of its child on the process's path.
// Otherwise, every quota from the process's cgroup up to /sys/fs/cgroup
// applies, so the one with the least room left is reported, with usage
// read from the cgroup that sets it.
// If there is no limit set, Total is nil.
// If the system is not containerized, this always returns nil.
func (s *Statter) ContainerCPU() (*Result, error) {
	if s.cgroupStatter == nil {
		return nil, nil //nolint: nilnil
	}

	counters, err := s.cgroupStatter.cpuCounters()
	if err != nil {
		return nil, xerrors.Errorf("get cpu counters: %w", err)
	}

	first := make([]cpuSample, len(counters))
	for i, c := range counters {
		first[i], err = s.sampleCPU(c)
		if err != nil {
			return nil, err
		}
	}

	// The measurements in /sys/fs/cgroup are counters.
	// We need to wait for a bit to get a difference.
	// Note that someone could reset the counter in the meantime.
	// We can't do anything about that.
	s.wait(s.sampleInterval)

	var (
		best         *Result
		bestHeadroom float64
	)
	for i, c := range counters {
		second, err := s.sampleCPU(c)
		if err != nil {
			return nil, err
		}

		used := second.used - first[i].used
		if used < 0 {
			// Someone reset the counter. Best we can do is count from zero.
			used = second.used
		}

		r := &Result{
			Unit:   "cores",
			Prefix: PrefixDefault,
		}
		// The wait can take longer than the sample interval, for example when
		// this process is throttled, so use the time that actually passed.
		if elapsed := second.at.Sub(first[i].at); elapsed > 0 {
			r.Used = float64(used) / float64(elapsed)
		}
		if c.total <= 0 {
			if best == nil {
				best = r
			}
			continue
		}

		// Ties go to the earlier counter, which is nearer to the process.
		r.Total = ptr.To(c.total)
		headroom := c.total - r.Used
		if best == nil || best.Total == nil || headroom < bestHeadroom {
			best = r
			bestHeadroom = headroom
		}
	}

	return best, nil
}

func (s *Statter) isCgroupV2() bool {
	return s.cgroupV2Detector(s.fs)
}

// ContainerMemory returns the memory usage of the container cgroup.
// On cgroup v2, if /sys/fs/cgroup is the root of the container's cgroup
// namespace, usage and limit are both read there. Otherwise, every
// memory.max from the process's cgroup up to /sys/fs/cgroup applies, so
// the one with the least room left is reported, with usage read from the
// cgroup that sets it.
// If the system is not containerized, this always returns nil.
func (s *Statter) ContainerMemory(p Prefix) (*Result, error) {
	if s.cgroupStatter == nil {
		return nil, nil //nolint: nilnil
	}

	return s.cgroupStatter.memory(p)
}

func currentProcCgroup(fs afero.Fs) (string, error) {
	data, err := afero.ReadFile(fs, procSelfCgroup)
	if err != nil {
		return "", xerrors.Errorf("read %v: %w", procSelfCgroup, err)
	}

	entries := strings.Split(strings.TrimSpace(string(data)), "\n")

	for _, entry := range entries {
		parts := strings.SplitN(strings.TrimSpace(entry), ":", 3)
		if len(parts) != 3 {
			return "", xerrors.Errorf("parse entry %v: expected at least 3 colon-separated fields in %q", procSelfCgroup, entry)
		}

		if parts[0] == "0" {
			return parts[2], nil
		}
	}

	return "", xerrors.Errorf("no cgroup entry for hierarchy 0 found")
}

// read an int64 value from path
func readInt64(fs afero.Fs, path string) (int64, error) {
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		return 0, xerrors.Errorf("read %s: %w", path, err)
	}

	val, err := strconv.ParseInt(string(bytes.TrimSpace(data)), 10, 64)
	if err != nil {
		return 0, xerrors.Errorf("parse %s: %w", path, err)
	}

	return val, nil
}

// read an int64 value from path at field idx separated by sep
func readInt64SepIdx(fs afero.Fs, path, sep string, idx int) (int64, error) {
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		return 0, xerrors.Errorf("read %s: %w", path, err)
	}

	parts := strings.Split(string(data), sep)
	if len(parts) < idx {
		return 0, xerrors.Errorf("expected line %q to have at least %d parts", string(data), idx+1)
	}

	val, err := strconv.ParseInt(strings.TrimSpace(parts[idx]), 10, 64)
	if err != nil {
		return 0, xerrors.Errorf("parse %s: %w", path, err)
	}

	return val, nil
}

// read the first int64 value from path prefixed with prefix
func readInt64Prefix(fs afero.Fs, path, prefix string) (int64, error) {
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		return 0, xerrors.Errorf("read %s: %w", path, err)
	}

	scn := bufio.NewScanner(bytes.NewReader(data))
	for scn.Scan() {
		line := strings.TrimSpace(scn.Text())
		if !strings.HasPrefix(line, prefix) {
			continue
		}

		parts := strings.Fields(line)
		if len(parts) != 2 {
			return 0, xerrors.Errorf("parse %s: expected two fields but got %s", path, line)
		}

		val, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil {
			return 0, xerrors.Errorf("parse %s: %w", path, err)
		}

		return val, nil
	}

	return 0, xerrors.Errorf("parse %s: did not find line with prefix %s", path, prefix)
}
