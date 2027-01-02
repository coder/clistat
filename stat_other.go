//go:build !linux

package clistat

import (
	"runtime"
)

func (s *Statter) hostCPUSample() (cpuSample, error) {
	times, err := s.hi.CPUTime()
	if err != nil {
		return cpuSample{}, err
	}
	return cpuSample{total: int64(times.Total()), idle: int64(times.Idle)}, nil
}

func (s *Statter) numCPU() int {
	return runtime.NumCPU()
}
