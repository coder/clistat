package clistat

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"

	"github.com/spf13/afero"
	"golang.org/x/xerrors"
	"tailscale.com/types/ptr"
)

// Paths for CgroupV2.
// Ref: https://docs.kernel.org/6.17/admin-guide/cgroup-v2.html
const (
	// Contains quota and period in microseconds separated by a space.
	cgroupV2CPUMax = "cpu.max"
	// Contains current CPU usage under usage_usec
	cgroupV2CPUStat = "cpu.stat"
	// Contains current cgroup memory usage in bytes.
	cgroupV2MemoryUsageBytes = "memory.current"
	// Contains max cgroup memory usage in bytes.
	cgroupV2MemoryMaxBytes = "memory.max"
	// Other memory stats - we are interested in total_inactive_file
	cgroupV2MemoryStat = "memory.stat"

	// Default period for cpu.max as documented in the kernel docs.
	// The default period is 100000 microseconds (100ms).
	// Ref: https://docs.kernel.org/6.17/admin-guide/cgroup-v2.html#cpu-interface-files
	cgroupV2DefaultPeriodUs = 100000

	// What is the maximum cgroup depth we support?
	// We only expect to see a depth of around 3-4 at max, but we
	// allow 10 to give us some headroom. If this limit is reached
	// in a real world setting, we should increase it and ensure
	// valid headroom is given.
	maxSupportedCgroupDepth = 10
)

var errExceededMaxSupportedCgroupDepth = xerrors.Errorf("exceeded max supported cgroup depth of %d", maxSupportedCgroupDepth)

type cgroupV2Statter struct {
	parent *cgroupV2Statter
	path   string
	fs     afero.Fs
	// namespaced is true when /sys/fs/cgroup is the root of the
	// container's cgroup namespace (it has cgroup.type). It is set
	// only on the process's own cgroup, not on its parents.
	//
	// On a namespaced mount, /sys/fs/cgroup is taken to be the
	// container's own cgroup. We have to make that assumption:
	// cgroups above the namespace root aren't visible, and containers
	// are a userspace concept, so the kernel doesn't record which
	// cgroup is the container's. Usage is read at /sys/fs/cgroup, so
	// it covers every process in the container, including nested
	// containers and services outside the process's cgroup.
	//
	// On a host-root mount, /sys/fs/cgroup is the host's root cgroup,
	// and only runtime-specific names tell which of the process's
	// ancestors is the container's cgroup. Rather than guessing from
	// names, we fall back to the walk from the process's cgroup (see
	// memoryWalk and cpuCountersWalk). The cost is that with no limit
	// on that path, it reports only the process's own cgroup, so
	// usage outside it is missed.
	namespaced bool
}

func newCgroupV2Statter(fs afero.Fs, path string, depth int) (*cgroupV2Statter, error) {
	var parent *cgroupV2Statter

	if depth >= maxSupportedCgroupDepth {
		return nil, errExceededMaxSupportedCgroupDepth
	}

	path = filepath.Clean(path)
	if parentPath := filepath.Dir(path); parentPath != path {
		var err error
		parent, err = newCgroupV2Statter(fs, parentPath, depth+1)
		if err != nil {
			return nil, err
		}
	}

	return &cgroupV2Statter{
		parent: parent,
		path:   filepath.Join(cgroupRootPath, path),
		fs:     fs,
	}, nil
}

// getFromParentOrFallback attempts to get a value from the parent cgroup
// when the current cgroup has no value set. If there is no parent, it
// calls the fallback function to determine the return value.
func getFromParentOrFallback[T any](
	s *cgroupV2Statter,
	getter func(*cgroupV2Statter) (T, error),
	fallback func() (T, error),
) (T, error) {
	if s.parent != nil {
		result, err := getter(s.parent)
		if err != nil {
			var zero T
			return zero, xerrors.Errorf("read parent: %w", err)
		}
		return result, nil
	}
	return fallback()
}

// root returns the cgroup at /sys/fs/cgroup, s's topmost ancestor or
// s itself if it has no parent.
func (s cgroupV2Statter) root() *cgroupV2Statter {
	c := &s
	for c.parent != nil {
		c = c.parent
	}
	return c
}

// rootChild returns s's ancestor directly below the root, s itself if
// its parent is the root, or nil if s is the root.
func (s cgroupV2Statter) rootChild() *cgroupV2Statter {
	if s.parent == nil {
		return nil
	}
	c := &s
	for c.parent.parent != nil {
		c = c.parent
	}
	return c
}

// cpuCounters returns the CPU counters that ContainerCPU samples.
//
// On a namespaced mount (see namespaced), it returns one counter for
// the whole container (see cpuCountersAtRoot).
//
// On a host-root mount, the walk from the process's cgroup is used (see
// cpuCountersWalk).
func (s cgroupV2Statter) cpuCounters() ([]cpuCounter, error) {
	if s.namespaced {
		return s.cpuCountersAtRoot()
	}
	return s.cpuCountersWalk()
}

// cpuCountersAtRoot returns a single counter that reads usage from the
// root's cpu.stat, so it covers the whole container.
//
// Its quota, however, is the smaller of the root's cpu.max and that of
// the root's child on the path to s, such as /init.scope. This is to
// accommodate envbox, which copies its outer container's quota onto
// /init.scope. That quota caps the whole container, so comparing the
// copy with usage of the whole container is right. And envbox sets the
// root's quota from the optional CODER_CPUS, so it can be missing or
// looser than the copy.
//
// Quotas further down, such as CPUQuota= on a systemd unit, cap only
// part of the container, so they are ignored. A quota on the root's
// child other than envbox's copy would still let Used exceed Total, but
// Docker, Kubernetes, sysbox and envbox don't set such quotas.
//
// Usage is converted using the quota's period, as in cpuCountersWalk
// (see #46).
func (s cgroupV2Statter) cpuCountersAtRoot() ([]cpuCounter, error) {
	var (
		total    float64
		periodUs float64
		found    bool
	)
	root := s.root()
	// The root's child comes first, so it wins a tie, and its period
	// is used to convert usage.
	for _, c := range []*cgroupV2Statter{s.rootChild(), root} {
		if c == nil {
			continue
		}
		quotaUs, p, ok, err := c.cpuMaxLocal()
		if err != nil {
			return nil, err
		}
		if ok && (!found || quotaUs/p < total) {
			total, periodUs, found = quotaUs/p, p, true
		}
	}
	if !found {
		var err error
		periodUs, err = s.cpuPeriod()
		if err != nil {
			return nil, xerrors.Errorf("get cpu period: %w", err)
		}
	}

	return []cpuCounter{{
		total: total,
		used: func() (float64, error) {
			usageUs, err := root.cpuUsageUsLocal()
			if err != nil {
				return 0, err
			}
			return float64(usageUs) / periodUs, nil
		},
	}}, nil
}

// cpuCountersWalk returns one counter for every cgroup, from s up to the
// root, whose cpu.max sets a quota. The kernel enforces each of these
// quotas, so the caller reports whichever has the least room left.
//
// Each counter reads usage from the cgroup that sets the quota. cpu.stat
// includes all descendants, so this counts sibling cgroups that share the
// quota (for example /docker/<id> next to /init.scope in docker-in-docker).
//
// If no cgroup sets a quota, it returns a single unlimited counter for s.
func (s cgroupV2Statter) cpuCountersWalk() ([]cpuCounter, error) {
	var counters []cpuCounter
	for c := &s; c != nil; c = c.parent {
		quotaUs, periodUs, ok, err := c.cpuMaxLocal()
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		counters = append(counters, cpuCounter{
			total: quotaUs / periodUs,
			used: func() (float64, error) {
				usageUs, err := s.cpuUsageUsAt(c)
				if err != nil {
					return 0, err
				}
				return float64(usageUs) / periodUs, nil
			},
		})
	}
	if len(counters) > 0 {
		return counters, nil
	}

	periodUs, err := s.cpuPeriod()
	if err != nil {
		return nil, xerrors.Errorf("get cpu period: %w", err)
	}

	return []cpuCounter{{
		used: func() (float64, error) {
			usageUs, err := s.cpuUsageUsLocal()
			if err != nil {
				return 0, err
			}
			return float64(usageUs) / periodUs, nil
		},
	}}, nil
}

// cpuMaxLocal reads this cgroup's own cpu.max. ok is false when the file
// does not exist or the quota is "max".
func (s cgroupV2Statter) cpuMaxLocal() (quotaUs, periodUs float64, ok bool, err error) {
	cpuMaxPath := filepath.Join(s.path, cgroupV2CPUMax)

	quota, err := readInt64SepIdx(s.fs, cpuMaxPath, " ", 0)
	if err != nil {
		if !errors.Is(err, strconv.ErrSyntax) && !errors.Is(err, fs.ErrNotExist) {
			return 0, 0, false, xerrors.Errorf("get cpu quota: %w", err)
		}
		return 0, 0, false, nil
	}

	period, err := readInt64SepIdx(s.fs, cpuMaxPath, " ", 1)
	if err != nil {
		return 0, 0, false, xerrors.Errorf("get cpu period: %w", err)
	}

	return float64(quota), float64(period), true, nil
}

// cpuUsageUsAt returns usage_usec for the quota set on c. If c does not
// expose cpu.stat, it falls back to the process's own cgroup.
func (s cgroupV2Statter) cpuUsageUsAt(c *cgroupV2Statter) (int64, error) {
	if usageUs, err := c.cpuUsageUsLocal(); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return 0, xerrors.Errorf("read limit owner cpu: %w", err)
		}
		// The limit owner does not expose cpu.stat, so fall back to the
		// process's own cgroup below.
	} else {
		return usageUs, nil
	}

	return s.cpuUsageUsLocal()
}

func (s cgroupV2Statter) cpuUsageUsLocal() (int64, error) {
	cpuStatPath := filepath.Join(s.path, cgroupV2CPUStat)

	usageUs, err := readInt64Prefix(s.fs, cpuStatPath, "usage_usec")
	if err != nil {
		return 0, xerrors.Errorf("get cgroupv2 cpu used: %w", err)
	}

	return usageUs, nil
}

func (s cgroupV2Statter) cpuPeriod() (float64, error) {
	cpuMaxPath := filepath.Join(s.path, cgroupV2CPUMax)

	periodUs, err := readInt64SepIdx(s.fs, cpuMaxPath, " ", 1)
	if err != nil {
		if !errors.Is(err, strconv.ErrSyntax) && !errors.Is(err, fs.ErrNotExist) {
			return 0, xerrors.Errorf("get cpu period: %w", err)
		}

		// If the value is not a valid integer or the cpu.max file does
		// not exist, try the parent or return the default period. This can
		// happen in system-level cgroups like init.scope where cpu.max may not exist.
		return getFromParentOrFallback(&s, (*cgroupV2Statter).cpuPeriod, func() (float64, error) {
			return cgroupV2DefaultPeriodUs, nil
		})
	}

	return float64(periodUs), nil
}

// memoryMaxLocal reads this cgroup's own memory.max. ok is false when the
// file does not exist or the value is "max".
func (s cgroupV2Statter) memoryMaxLocal() (maxBytes float64, ok bool, err error) {
	memoryMaxPath := filepath.Join(s.path, cgroupV2MemoryMaxBytes)

	maxUsageBytes, err := readInt64(s.fs, memoryMaxPath)
	if err != nil {
		if !errors.Is(err, strconv.ErrSyntax) && !errors.Is(err, fs.ErrNotExist) {
			return 0, false, xerrors.Errorf("read memory total: %w", err)
		}
		return 0, false, nil
	}

	return float64(maxUsageBytes), true, nil
}

// memoryUsedAt returns memory.current minus inactive_file for the limit
// set on c. memory.current includes all descendants, so this counts
// sibling cgroups that share the limit. If c does not expose these files,
// it falls back to the process's own cgroup.
func (s cgroupV2Statter) memoryUsedAt(c *cgroupV2Statter) (float64, error) {
	if used, err := c.memoryUsedLocal(); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return 0, xerrors.Errorf("read limit owner memory: %w", err)
		}
		// The limit owner does not expose usage files, so fall back to
		// the process's own cgroup below.
	} else {
		return float64(used), nil
	}

	used, err := s.memoryUsed()
	if err != nil {
		return 0, err
	}
	return float64(used), nil
}

// memoryUsedLocal reads usage from this cgroup's own files only.
func (s cgroupV2Statter) memoryUsedLocal() (int64, error) {
	currUsageBytes, err := readInt64(s.fs, filepath.Join(s.path, cgroupV2MemoryUsageBytes))
	if err != nil {
		return 0, xerrors.Errorf("read memory current: %w", err)
	}

	inactiveFileBytes, err := readInt64Prefix(s.fs, filepath.Join(s.path, cgroupV2MemoryStat), "inactive_file")
	if err != nil {
		return 0, xerrors.Errorf("read memory stat inactive_file: %w", err)
	}

	return currUsageBytes - inactiveFileBytes, nil
}

// memoryUsed reads usage for this cgroup, taking each file from the
// nearest cgroup that has it.
func (s cgroupV2Statter) memoryUsed() (int64, error) {
	currUsageBytes, err := s.memoryCurrentBytes()
	if err != nil {
		return 0, xerrors.Errorf("read memory usage: %w", err)
	}

	inactiveFileBytes, err := s.memoryInactiveFileBytes()
	if err != nil {
		return 0, xerrors.Errorf("read memory stats: %w", err)
	}

	return currUsageBytes - inactiveFileBytes, nil
}

func (s cgroupV2Statter) memoryCurrentBytes() (int64, error) {
	memoryUsagePath := filepath.Join(s.path, cgroupV2MemoryUsageBytes)

	currUsageBytes, err := readInt64(s.fs, memoryUsagePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return 0, xerrors.Errorf("read memory current: %w", err)
		}

		// If the memory current file does not exist, try the parent or return error.
		return getFromParentOrFallback(&s, (*cgroupV2Statter).memoryCurrentBytes, func() (int64, error) {
			return 0, xerrors.Errorf("read memory current: %w", err)
		})
	}

	return currUsageBytes, nil
}

func (s cgroupV2Statter) memoryInactiveFileBytes() (int64, error) {
	memoryStatPath := filepath.Join(s.path, cgroupV2MemoryStat)

	inactiveFileBytes, err := readInt64Prefix(s.fs, memoryStatPath, "inactive_file")
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return 0, xerrors.Errorf("read memory stat inactive_file: %w", err)
		}

		// If the memory stat file does not exist, try the parent or return error.
		return getFromParentOrFallback(&s, (*cgroupV2Statter).memoryInactiveFileBytes, func() (int64, error) {
			return 0, xerrors.Errorf("read memory stat inactive_file: %w", err)
		})
	}

	return inactiveFileBytes, nil
}

// memory returns the memory usage and limit that ContainerMemory reports.
//
// On a namespaced mount (see namespaced), both are read at
// /sys/fs/cgroup, whose memory.max is the container's limit. Limits below
// it are ignored: Docker, Kubernetes, sysbox and envbox don't set one,
// and comparing a child's limit with usage of the whole container would
// overstate how full the child is.
//
// On a host-root mount, the walk from the process's cgroup is used (see
// memoryWalk).
func (s cgroupV2Statter) memory(p Prefix) (*Result, error) {
	if s.namespaced {
		return s.root().memoryLocal(p)
	}
	return s.memoryWalk(p)
}

// memoryLocal reads usage and limit from this cgroup's own files only.
func (s cgroupV2Statter) memoryLocal(p Prefix) (*Result, error) {
	used, err := s.memoryUsedLocal()
	if err != nil {
		return nil, err
	}
	limit, ok, err := s.memoryMaxLocal()
	if err != nil {
		return nil, err
	}

	r := &Result{Unit: "B", Prefix: p, Used: float64(used)}
	if ok {
		r.Total = ptr.To(limit)
	}
	return r, nil
}

// memoryWalk reports the memory limit with the least room left, from s up
// to the root.
func (s cgroupV2Statter) memoryWalk(p Prefix) (*Result, error) {
	// https://docs.kernel.org/6.17/admin-guide/cgroup-v2.html#memory-interface-files
	r := &Result{
		Unit:   "B",
		Prefix: p,
	}

	// The kernel charges memory to every cgroup from s up to the root and
	// fails the allocation if any of them is over its memory.max. Report
	// the limit with the least room left, since that one is hit first.
	// Ties go to the cgroup nearest to s.
	var headroom float64
	for c := &s; c != nil; c = c.parent {
		limit, ok, err := c.memoryMaxLocal()
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		used, err := s.memoryUsedAt(c)
		if err != nil {
			return nil, err
		}

		if r.Total == nil || limit-used < headroom {
			r.Total = ptr.To(limit)
			r.Used = used
			headroom = limit - used
		}
	}
	if r.Total != nil {
		return r, nil
	}

	used, err := s.memoryUsed()
	if err != nil {
		return nil, err
	}

	r.Used = float64(used)
	return r, nil
}
