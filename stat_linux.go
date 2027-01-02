package clistat

import (
	"bufio"
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"github.com/spf13/afero"
)

// Read aggregate ticks directly. Converting cumulative CPU seconds to a
// time.Duration can overflow on machines with many cores and long uptimes.
func (s *Statter) hostCPUSample() (cpuSample, error) {
	f, err := s.fs.Open("/proc/stat")
	if err != nil {
		return cpuSample{}, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() && scanner.Err() != nil {
		return cpuSample{}, scanner.Err()
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuSample{}, fmt.Errorf("missing aggregate CPU counters in /proc/stat")
	}

	// Use user through steal, as in go-sysinfo. Guest and guest_nice
	// are already included in user and nice.
	var sample cpuSample
	for i, field := range fields[1:min(len(fields), 9)] {
		ticks, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return cpuSample{}, fmt.Errorf("parse /proc/stat CPU counter: %w", err)
		}
		sample.total += ticks
		if i == 3 {
			sample.idle = ticks
		}
	}
	return sample, nil
}

func (s *Statter) numCPU() int {
	procCPUInfo, err := afero.ReadFile(s.fs, "/proc/cpuinfo")
	if err != nil {
		// If we have an issue reading from `/proc/cpuinfo`
		// we instead fallback to `runtime.NumCPU`.
		s.logger.Debug(context.Background(), "unable to read `/proc/cpuinfo`, falling back to `runtime.NumCPU()`")
		return runtime.NumCPU()
	}

	cpuInfo := strings.Split(string(procCPUInfo), "\n")
	cpuCount := 0

	for _, line := range cpuInfo {
		if line == "" {
			continue
		}

		parts := strings.Split(line, ":")

		if len(parts) > 1 && strings.TrimSpace(parts[0]) == "processor" {
			cpuCount += 1
		}
	}

	return cpuCount
}
