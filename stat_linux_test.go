//go:build linux

package clistat

import (
	_ "embed"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHostCPUTicks(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, before, after string
		used                float64
	}{
		{"idle exceeds duration range", "cpu 100 0 0 1000000000000", "cpu 12900 0 0 1000000038400", 128},
		{"ignore guest counters and individual CPUs", "cpu 1 1 1 1 1 1 1 1 0 0", "cpu 2 2 2 8 2 2 2 2 1 1\ncpu0 1 2 3 4", 256},
		{"no change", "cpu 1 2 3 4", "cpu 1 2 3 4", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fs := initFS(t, map[string]string{"/proc/stat": tt.before})
			s := Statter{fs: fs, nproc: 512, wait: func(time.Duration) {
				mungeFS(t, fs, "/proc/stat", tt.after)
			}}
			r, err := s.HostCPU()
			require.NoError(t, err)
			require.Equal(t, tt.used, r.Used)
		})
	}
}

func TestHostCPUInvalidStat(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"", "cpu 1 2", "cpu0 1 2 3 4", "cpu 1 2 bad 4"} {
		s := Statter{fs: initFS(t, map[string]string{"/proc/stat": line})}
		_, err := s.HostCPU()
		require.ErrorContains(t, err, "get first cpu sample")
	}
}

func TestLinuxNumCPU(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cpuInfo       string
		expectedCount int
	}{
		{
			name:          "Raspberry Pi 5 (4 CPU)",
			cpuInfo:       procCPUInfoRaspberryPi5,
			expectedCount: 4,
		},
		{
			name:          "EU Coder Workspace (96 CPU)",
			cpuInfo:       procCPUInfoCoderWorkspaceEU,
			expectedCount: 96,
		},
		{
			name:          "UpCloud Cloud Server (1 CPU)",
			cpuInfo:       procCPUInfoUpCloud,
			expectedCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, map[string]string{
				"/proc/cpuinfo": tt.cpuInfo,
			})

			s, err := New(WithFS(fs))
			require.NoError(t, err)

			cpuCount := s.numCPU()
			require.Equal(t, tt.expectedCount, cpuCount)
		})
	}
}

//go:embed testdata/cpuinfo/raspberrypi5
var procCPUInfoRaspberryPi5 string

//go:embed testdata/cpuinfo/coderworkspaceeu
var procCPUInfoCoderWorkspaceEU string

//go:embed testdata/cpuinfo/upcloud
var procCPUInfoUpCloud string
