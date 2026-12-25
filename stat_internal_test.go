package clistat

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"tailscale.com/types/ptr"
)

func TestResultString(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		Expected string
		Result   Result
	}{
		{
			Expected: "1.23/5.68 quatloos (22%)",
			Result:   Result{Used: 1.234, Total: ptr.To(5.678), Unit: "quatloos"},
		},
		{
			Expected: "0/0 HP",
			Result:   Result{Used: 0.0, Total: ptr.To(0.0), Unit: "HP"},
		},
		{
			Expected: "123 seconds",
			Result:   Result{Used: 123.01, Total: nil, Unit: "seconds"},
		},
		{
			Expected: "12.3",
			Result:   Result{Used: 12.34, Total: nil, Unit: ""},
		},
		{
			Expected: "1.5 KiB",
			Result:   Result{Used: 1536, Total: nil, Unit: "B", Prefix: PrefixKibi},
		},
		{
			Expected: "1.23 things",
			Result:   Result{Used: 1.234, Total: nil, Unit: "things"},
		},
		{
			Expected: "0/100 TiB (0%)",
			Result:   Result{Used: 1, Total: ptr.To(100.0 * float64(PrefixTebi)), Unit: "B", Prefix: PrefixTebi},
		},
		{
			Expected: "0.5/8 cores (6%)",
			Result:   Result{Used: 0.5, Total: ptr.To(8.0), Unit: "cores"},
		},
	} {
		assert.Equal(t, tt.Expected, tt.Result.String())
	}
}

func TestStatter(t *testing.T) {
	t.Parallel()

	// We cannot make many assertions about the data we get back
	// for host-specific measurements because these tests could
	// and should run successfully on any OS.
	// The best we can do is assert that it is non-zero.
	t.Run("HostOnly", func(t *testing.T) {
		t.Parallel()
		fs := initFS(t, fsHostOnly)
		s, err := New(WithFS(fs))
		require.NoError(t, err)
		t.Run("HostCPU", func(t *testing.T) {
			t.Parallel()
			cpu, err := s.HostCPU()
			require.NoError(t, err)
			// assert.NotZero(t, cpu.Used) // HostCPU can sometimes be zero.
			assert.NotZero(t, cpu.Total)
			assert.Equal(t, "cores", cpu.Unit)
		})

		t.Run("HostMemory", func(t *testing.T) {
			t.Parallel()
			mem, err := s.HostMemory(PrefixDefault)
			require.NoError(t, err)
			assert.NotZero(t, mem.Used)
			assert.NotZero(t, mem.Total)
			assert.Equal(t, "B", mem.Unit)
		})

		t.Run("HostDisk", func(t *testing.T) {
			t.Parallel()
			disk, err := s.Disk(PrefixDefault, "") // default to home dir
			require.NoError(t, err)
			assert.NotZero(t, disk.Used)
			assert.NotZero(t, disk.Total)
			assert.Equal(t, "B", disk.Unit)
		})
	})

	t.Run("RealMemory", func(t *testing.T) {
		t.Parallel()

		fs := afero.NewOsFs()
		s, err := New(WithFS(fs))
		require.NoError(t, err)

		mem, err := s.HostMemory(PrefixDefault)
		require.NoError(t, err)
		assert.NotNil(t, mem)
		assert.NotZero(t, mem.Used, "Memory usage should be non-zero")
		assert.NotZero(t, mem.Total, "Total memory should be non-zero")
		assert.True(t, *mem.Total > mem.Used, "Total memory should be greater than used memory")
	})

	// Sometimes we do need to "fake" some stuff
	// that happens while we wait.
	// withElapsed also moves the clock forward by elapsed.
	withElapsed := func(elapsed time.Duration, waitF func(time.Duration)) Option {
		return func(s *Statter) {
			now := time.Unix(0, 0)
			s.now = func() time.Time { return now }
			s.wait = func(d time.Duration) {
				waitF(d)
				now = now.Add(elapsed)
			}
		}
	}

	// withWait moves the clock forward by the default sample interval.
	withWait := func(waitF func(time.Duration)) Option {
		return withElapsed(100*time.Millisecond, waitF)
	}

	// Other times we just want things to run fast.
	withNoWait := func(s *Statter) {
		s.wait = func(time.Duration) {}
	}

	// We don't want to use the actual host CPU here.
	withNproc := func(n int) Option {
		return func(s *Statter) {
			s.nproc = n
		}
	}

	withIsCgroupV2 := func(state bool) Option {
		return func(s *Statter) {
			s.cgroupV2Detector = func(_ afero.Fs) bool {
				return state
			}
		}
	}

	// Used must be CPU time divided by the time that passed, whatever the
	// quota period and the sample interval are.
	t.Run("ContainerCPU/Elapsed", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name     string
			periodUs int64
			usageUs  int64
			interval time.Duration
			elapsed  time.Duration
			expected float64
		}{
			{"DefaultPeriod", 100000, 60000, 100 * time.Millisecond, 100 * time.Millisecond, 0.6},
			{"ShortPeriod", 50000, 60000, 100 * time.Millisecond, 100 * time.Millisecond, 0.6},
			{"LongInterval", 100000, 600000, time.Second, time.Second, 0.6},
			{"LateWakeup", 100000, 60000, 100 * time.Millisecond, 150 * time.Millisecond, 0.4},
			{"ClockDidNotAdvance", 100000, 60000, 100 * time.Millisecond, 0, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				t.Run("CgroupV1", func(t *testing.T) {
					t.Parallel()

					fs := initFS(t, fsContainerCgroupV1)
					mungeFS(t, fs, cgroupV1CFSPeriodUs, strconv.FormatInt(tc.periodUs, 10))
					mungeFS(t, fs, cgroupV1CFSQuotaUs, strconv.FormatInt(tc.periodUs, 10))
					fakeWait := func(time.Duration) {
						mungeFS(t, fs, cgroupV1CPUAcctUsage, strconv.FormatInt(tc.usageUs*1000, 10))
					}
					s, err := New(WithFS(fs), WithSampleInterval(tc.interval), withElapsed(tc.elapsed, fakeWait), withIsCgroupV2(false))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.InDelta(t, tc.expected, cpu.Used, 1e-9)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.0, *cpu.Total)
				})

				t.Run("CgroupV2", func(t *testing.T) {
					t.Parallel()

					fs := initFS(t, fsContainerCgroupV2)
					mungeFS(t, fs, filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUMax), fmt.Sprintf("%d %d", tc.periodUs, tc.periodUs))
					fakeWait := func(time.Duration) {
						mungeFS(t, fs, filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", tc.usageUs))
					}
					s, err := New(WithFS(fs), WithSampleInterval(tc.interval), withElapsed(tc.elapsed, fakeWait), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.InDelta(t, tc.expected, cpu.Used, 1e-9)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.0, *cpu.Total)
				})
			})
		}
	})

	// For container-specific measurements, everything we need
	// can be read from the filesystem. We control the FS, so
	// we control the data.
	t.Run("CgroupV1", func(t *testing.T) {
		t.Parallel()

		t.Run("ContainerCPU/Limit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV1)
			fakeWait := func(time.Duration) {
				// Fake 1 second in ns of usage
				mungeFS(t, fs, cgroupV1CPUAcctUsage, "100000000")
			}
			s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(false))
			require.NoError(t, err)

			cpu, err := s.ContainerCPU()
			require.NoError(t, err)

			require.NotNil(t, cpu)
			assert.Equal(t, 1.0, cpu.Used)
			require.NotNil(t, cpu.Total)
			assert.Equal(t, 2.5, *cpu.Total)
			assert.Equal(t, "cores", cpu.Unit)
		})

		t.Run("ContainerCPU/NoLimit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV1NoLimit)
			fakeWait := func(time.Duration) {
				// Fake 1 second in ns of usage
				mungeFS(t, fs, cgroupV1CPUAcctUsage, "100000000")
			}
			s, err := New(WithFS(fs), withNproc(2), withWait(fakeWait), withIsCgroupV2(false))
			require.NoError(t, err)

			cpu, err := s.ContainerCPU()
			require.NoError(t, err)

			require.NotNil(t, cpu)
			assert.Equal(t, 1.0, cpu.Used)
			require.Nil(t, cpu.Total)
			assert.Equal(t, "cores", cpu.Unit)
		})

		t.Run("ContainerCPU/AltPath", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV1AltPath)
			fakeWait := func(time.Duration) {
				// Fake 1 second in ns of usage
				mungeFS(t, fs, "/sys/fs/cgroup/cpuacct/cpuacct.usage", "100000000")
			}
			s, err := New(WithFS(fs), withNproc(2), withWait(fakeWait), withIsCgroupV2(false))
			require.NoError(t, err)

			cpu, err := s.ContainerCPU()
			require.NoError(t, err)

			require.NotNil(t, cpu)
			assert.Equal(t, 1.0, cpu.Used)
			require.NotNil(t, cpu.Total)
			assert.Equal(t, 2.5, *cpu.Total)
			assert.Equal(t, "cores", cpu.Unit)
		})

		t.Run("ContainerMemory", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV1)
			s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(false))
			require.NoError(t, err)

			mem, err := s.ContainerMemory(PrefixDefault)
			require.NoError(t, err)

			require.NotNil(t, mem)
			assert.Equal(t, 268435456.0, mem.Used)
			assert.NotNil(t, mem.Total)
			assert.Equal(t, 1073741824.0, *mem.Total)
			assert.Equal(t, "B", mem.Unit)
		})

		t.Run("ContainerMemory/NoLimit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV1NoLimit)
			s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(false))
			require.NoError(t, err)

			mem, err := s.ContainerMemory(PrefixDefault)
			require.NoError(t, err)

			require.NotNil(t, mem)
			assert.Equal(t, 268435456.0, mem.Used)
			assert.Nil(t, mem.Total)
			assert.Equal(t, "B", mem.Unit)
		})

		t.Run("ContainerMemory/NoLimit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV1DockerNoMemoryLimit)
			s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(false))
			require.NoError(t, err)

			mem, err := s.ContainerMemory(PrefixDefault)
			require.NoError(t, err)

			require.NotNil(t, mem)
			assert.Equal(t, 268435456.0, mem.Used)
			assert.Nil(t, mem.Total)
			assert.Equal(t, "B", mem.Unit)
		})
	})

	t.Run("CgroupV2", func(t *testing.T) {
		t.Parallel()

		t.Run("ContainerCPU/Limit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV2)
			fakeWait := func(time.Duration) {
				mungeFS(t, fs, filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUStat), "usage_usec 100000")
			}
			s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))

			require.NoError(t, err)
			cpu, err := s.ContainerCPU()
			require.NoError(t, err)

			require.NotNil(t, cpu)
			assert.Equal(t, 1.0, cpu.Used)
			require.NotNil(t, cpu.Total)
			assert.Equal(t, 2.5, *cpu.Total)
			assert.Equal(t, "cores", cpu.Unit)
		})

		t.Run("ContainerCPU/NoLimit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV2NoLimit)
			fakeWait := func(time.Duration) {
				mungeFS(t, fs, filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUStat), "usage_usec 100000")
			}
			s, err := New(WithFS(fs), withNproc(2), withWait(fakeWait), withIsCgroupV2(true))
			require.NoError(t, err)

			cpu, err := s.ContainerCPU()
			require.NoError(t, err)

			require.NotNil(t, cpu)
			assert.Equal(t, 1.0, cpu.Used)
			require.Nil(t, cpu.Total)
			assert.Equal(t, "cores", cpu.Unit)
		})

		t.Run("ContainerMemory/Limit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV2)
			s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
			require.NoError(t, err)

			mem, err := s.ContainerMemory(PrefixDefault)
			require.NoError(t, err)

			require.NotNil(t, mem)
			assert.Equal(t, 268435456.0, mem.Used)
			assert.NotNil(t, mem.Total)
			assert.Equal(t, 1073741824.0, *mem.Total)
			assert.Equal(t, "B", mem.Unit)
		})

		t.Run("ContainerMemory/NoLimit", func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, fsContainerCgroupV2NoLimit)
			s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
			require.NoError(t, err)

			mem, err := s.ContainerMemory(PrefixDefault)
			require.NoError(t, err)

			require.NotNil(t, mem)
			assert.Equal(t, 268435456.0, mem.Used)
			assert.Nil(t, mem.Total)
			assert.Equal(t, "B", mem.Unit)
		})

		t.Run("Kubernetes", func(t *testing.T) {
			t.Parallel()

			t.Run("CPU/Limit", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2KubernetesWithLimits)
				fakeWait := func(time.Duration) {
					mungeFS(t, fs, filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat), "usage_usec 100000")
				}
				s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
				require.NoError(t, err)

				cpu, err := s.ContainerCPU()
				require.NoError(t, err)

				require.NotNil(t, cpu)
				assert.Equal(t, 1.0, cpu.Used)
				require.NotNil(t, cpu.Total)
				assert.Equal(t, 2.5, *cpu.Total)
				assert.Equal(t, "cores", cpu.Unit)
			})

			t.Run("CPU/LimitInParent", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2Kubernetes)
				mungeFS(t, fs, filepath.Join(cgroupRootPath, "kubepods.slice", cgroupV2CPUMax), "250000 100000")
				fakeWait := func(time.Duration) {
					mungeFS(t, fs, filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat), "usage_usec 100000")
				}
				s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
				require.NoError(t, err)

				cpu, err := s.ContainerCPU()
				require.NoError(t, err)

				require.NotNil(t, cpu)
				assert.Equal(t, 1.0, cpu.Used)
				require.NotNil(t, cpu.Total)
				assert.Equal(t, 2.5, *cpu.Total)
				assert.Equal(t, "cores", cpu.Unit)
			})

			t.Run("CPU/NoLimit", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2Kubernetes)
				fakeWait := func(time.Duration) {
					mungeFS(t, fs, filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat), "usage_usec 100000")
				}
				s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
				require.NoError(t, err)

				cpu, err := s.ContainerCPU()
				require.NoError(t, err)

				require.NotNil(t, cpu)
				assert.Equal(t, 1.0, cpu.Used)
				require.Nil(t, cpu.Total)
				assert.Equal(t, "cores", cpu.Unit)
			})

			t.Run("CPU/InitScopeFallback", func(t *testing.T) {
				t.Parallel()

				// Test RKE2/sysbox scenario where /init.scope cgroup doesn't have
				// cpu.max but the root cgroup does. The period should be read from
				// the parent (root) cgroup.
				fs := initFS(t, fsContainerCgroupV2InitScope)
				fakeWait := func(time.Duration) {
					mungeFS(t, fs, filepath.Join(cgroupRootPath, cgroupV2CPUStat), "usage_usec 100000")
					mungeFS(t, fs, filepath.Join(cgroupRootPath, "init.scope", cgroupV2CPUStat), "usage_usec 100000")
				}
				s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
				require.NoError(t, err)

				cpu, err := s.ContainerCPU()
				require.NoError(t, err)

				require.NotNil(t, cpu)
				assert.Equal(t, 1.0, cpu.Used)
				require.Nil(t, cpu.Total) // quota is "max" so no limit
				assert.Equal(t, "cores", cpu.Unit)
			})

			t.Run("CPU/InitScopeDefaultPeriod", func(t *testing.T) {
				t.Parallel()

				// Test scenario where cpu.max doesn't exist at any level in the
				// hierarchy. Per kernel docs, the default period is 100000us (100ms).
				fs := initFS(t, fsContainerCgroupV2InitScopeNoCPUMax)
				fakeWait := func(time.Duration) {
					mungeFS(t, fs, filepath.Join(cgroupRootPath, cgroupV2CPUStat), "usage_usec 100000")
					mungeFS(t, fs, filepath.Join(cgroupRootPath, "init.scope", cgroupV2CPUStat), "usage_usec 100000")
				}
				s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
				require.NoError(t, err)

				cpu, err := s.ContainerCPU()
				require.NoError(t, err)

				require.NotNil(t, cpu)
				// With default period of 100000us, usage_usec 100000 = 1.0 core
				assert.Equal(t, 1.0, cpu.Used)
				require.Nil(t, cpu.Total) // no limit anywhere
				assert.Equal(t, "cores", cpu.Unit)
			})

			t.Run("Memory/Limit", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2KubernetesWithLimits)
				s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
				require.NoError(t, err)

				mem, err := s.ContainerMemory(PrefixDefault)
				require.NoError(t, err)

				require.NotNil(t, mem)
				assert.Equal(t, 268435456.0, mem.Used)
				assert.NotNil(t, mem.Total)
				assert.Equal(t, 1073741824.0, *mem.Total)
				assert.Equal(t, "B", mem.Unit)
			})

			t.Run("Memory/LimitInParent", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2Kubernetes)
				mungeFS(t, fs, filepath.Join(cgroupRootPath, "kubepods.slice", cgroupV2MemoryMaxBytes), "1073741824")

				s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
				require.NoError(t, err)

				mem, err := s.ContainerMemory(PrefixDefault)
				require.NoError(t, err)

				require.NotNil(t, mem)
				assert.Equal(t, 268435456.0, mem.Used)
				assert.NotNil(t, mem.Total)
				assert.Equal(t, 1073741824.0, *mem.Total)
				assert.Equal(t, "B", mem.Unit)
			})

			t.Run("Memory/NoLimit", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2Kubernetes)
				s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
				require.NoError(t, err)

				mem, err := s.ContainerMemory(PrefixDefault)
				require.NoError(t, err)

				require.NotNil(t, mem)
				assert.Equal(t, 268435456.0, mem.Used)
				assert.Nil(t, mem.Total)
				assert.Equal(t, "B", mem.Unit)
			})

			t.Run("Memory/CurrentInParent", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2KubernetesMissingMemoryCurrent)
				s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
				require.NoError(t, err)

				mem, err := s.ContainerMemory(PrefixDefault)
				require.NoError(t, err)

				require.NotNil(t, mem)
				assert.Equal(t, 268435456.0, mem.Used)
				assert.Equal(t, "B", mem.Unit)
			})

			t.Run("Memory/StatInParent", func(t *testing.T) {
				t.Parallel()

				fs := initFS(t, fsContainerCgroupV2KubernetesMissingMemoryStat)
				s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
				require.NoError(t, err)

				mem, err := s.ContainerMemory(PrefixDefault)
				require.NoError(t, err)

				require.NotNil(t, mem)
				assert.Equal(t, 268435456.0, mem.Used)
				assert.Equal(t, "B", mem.Unit)
			})
		})

		t.Run("NestedContainer", func(t *testing.T) {
			t.Parallel()

			// The process runs in /init.scope, and a container
			// started inside the container runs outside it. Each kind
			// of /sys/fs/cgroup mount is tested separately.

			const (
				mib = 1 << 20
				gib = 1 << 30
			)

			t.Run("HostRootMount", func(t *testing.T) {
				t.Parallel()

				// This is a host-root mount: /sys/fs/cgroup is the host's
				// root cgroup (no cgroup.type), with the workspace below
				// it. Host-root mounts use the walk from the process's
				// cgroup, so these tests cover that walk.
				//
				// The process runs in the workspace's /init.scope. A
				// container started inside the workspace gets a cgroup
				// below the workspace's but outside /init.scope, so the
				// workspace's limits cover it but /init.scope's don't.

				// workspace is the workspace container's cgroup, below the
				// host root.
				workspace := "system.slice/docker-0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c.scope"
				root := filepath.Join(cgroupRootPath, workspace)
				initScope := filepath.Join(root, "init.scope")
				// nested is the cgroup of a container started inside the
				// workspace.
				nested := filepath.Join(root, "system.slice/docker-aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f.scope")
				procCgroup := "0::/" + workspace + "/init.scope"

				memoryFS := func(t *testing.T, initScopeMax string, rootUsed, initScopeUsed int64) afero.Fs {
					t.Helper()
					return initFS(t, map[string]string{
						procOneCgroup:  procCgroup,
						procSelfCgroup: procCgroup,
						procMounts:     fsContainerCgroupV2[procMounts],

						filepath.Join(root, "cgroup.type"):                 "domain",
						filepath.Join(initScope, "cgroup.type"):            "domain",
						filepath.Join(root, cgroupV2MemoryMaxBytes):        strconv.Itoa(gib),
						filepath.Join(root, cgroupV2MemoryUsageBytes):      strconv.FormatInt(rootUsed, 10),
						filepath.Join(root, cgroupV2MemoryStat):            "inactive_file 0",
						filepath.Join(initScope, cgroupV2MemoryMaxBytes):   initScopeMax,
						filepath.Join(initScope, cgroupV2MemoryUsageBytes): strconv.FormatInt(initScopeUsed, 10),
						filepath.Join(initScope, cgroupV2MemoryStat):       "inactive_file 0",
						filepath.Join(nested, cgroupV2MemoryMaxBytes):      "max",
						filepath.Join(nested, cgroupV2MemoryUsageBytes):    strconv.FormatInt(rootUsed-initScopeUsed, 10),
						filepath.Join(nested, cgroupV2MemoryStat):          "inactive_file 0",
					})
				}

				cpuFS := func(t *testing.T, initScopeMax string) afero.Fs {
					t.Helper()
					return initFS(t, map[string]string{
						procOneCgroup:  procCgroup,
						procSelfCgroup: procCgroup,
						procMounts:     fsContainerCgroupV2[procMounts],

						filepath.Join(root, "cgroup.type"):        "domain",
						filepath.Join(initScope, "cgroup.type"):   "domain",
						filepath.Join(root, cgroupV2CPUMax):       "200000 100000",
						filepath.Join(root, cgroupV2CPUStat):      "usage_usec 0",
						filepath.Join(initScope, cgroupV2CPUMax):  initScopeMax,
						filepath.Join(initScope, cgroupV2CPUStat): "usage_usec 0",
						filepath.Join(nested, cgroupV2CPUMax):     "max 100000",
						filepath.Join(nested, cgroupV2CPUStat):    "usage_usec 0",
					})
				}

				// sampleCPU makes /init.scope use initScopeUs and the nested
				// container use nestedUs during the sample interval.
				sampleCPU := func(t *testing.T, fs afero.Fs, initScopeUs, nestedUs int64) func(time.Duration) {
					return func(time.Duration) {
						mungeFS(t, fs, filepath.Join(root, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", initScopeUs+nestedUs))
						mungeFS(t, fs, filepath.Join(initScope, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", initScopeUs))
						mungeFS(t, fs, filepath.Join(nested, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", nestedUs))
					}
				}

				t.Run("Memory/UsageFromLimitOwner", func(t *testing.T) {
					t.Parallel()

					// Only the workspace sets a limit. Usage must include the
					// nested container.
					fs := memoryFS(t, "max", 850*mib, 10*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(850*mib), mem.Used)
					require.NotNil(t, mem.Total)
					assert.Equal(t, float64(gib), *mem.Total)
				})

				t.Run("Memory/AncestorLimitHitFirst", func(t *testing.T) {
					t.Parallel()

					// /init.scope has a 600 MiB limit and uses 10 MiB, but the
					// nested container has used most of the workspace's 1 GiB.
					// The workspace has less room left, so it is reported.
					fs := memoryFS(t, strconv.Itoa(600*mib), 860*mib, 10*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(860*mib), mem.Used)
					require.NotNil(t, mem.Total)
					assert.Equal(t, float64(gib), *mem.Total)
				})

				t.Run("Memory/NearestLimitHitFirst", func(t *testing.T) {
					t.Parallel()

					// /init.scope uses 550 of its 600 MiB, while the workspace
					// has 400 MiB left. /init.scope has less room, so it is
					// reported.
					fs := memoryFS(t, strconv.Itoa(600*mib), 624*mib, 550*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(550*mib), mem.Used)
					require.NotNil(t, mem.Total)
					assert.Equal(t, float64(600*mib), *mem.Total)
				})

				t.Run("CPU/UsageFromLimitOwner", func(t *testing.T) {
					t.Parallel()

					// Only the workspace sets a quota. Usage must include the
					// nested container.
					fs := cpuFS(t, "max 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 150000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.51, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 2.0, *cpu.Total)
				})

				t.Run("CPU/AncestorLimitHitFirst", func(t *testing.T) {
					t.Parallel()

					// /init.scope has a 1.5 core quota and uses 0.01, but the
					// nested container uses 1.8 of the workspace's 2 cores.
					fs := cpuFS(t, "150000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 180000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.81, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 2.0, *cpu.Total)
				})

				t.Run("CPU/NearestLimitHitFirst", func(t *testing.T) {
					t.Parallel()

					// /init.scope uses 1.4 of its 1.5 cores, while the
					// workspace has 0.5 cores left. /init.scope has less room.
					fs := cpuFS(t, "150000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 140000, 10000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.4, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.5, *cpu.Total)
				})
			})

			t.Run("NamespacedMount", func(t *testing.T) {
				t.Parallel()

				// This is a namespaced mount: /sys/fs/cgroup is the root of
				// the container's cgroup namespace (it has cgroup.type) and is
				// taken to be the container's own cgroup, so usage and the
				// memory limit are read there. The CPU limit is the smaller of
				// the root's quota and that of the root's child on the
				// process's path.
				//
				// The process runs in /init.scope. A container started inside
				// the container gets a cgroup below the root but outside
				// /init.scope.

				root := cgroupRootPath
				initScope := filepath.Join(root, "init.scope")
				// nested is the cgroup of a container started inside the
				// container.
				nested := filepath.Join(root, "docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f")

				// memoryFS sets memory.max on the root and /init.scope. The
				// nested container's memory.current is set to
				// rootUsed - initScopeUsed, so the root's usage covers both
				// children, as on a real kernel.
				memoryFS := func(t *testing.T, rootMax, initScopeMax string, rootUsed, initScopeUsed int64) afero.Fs {
					t.Helper()
					return initFS(t, map[string]string{
						procOneCgroup:  "0::/init.scope",
						procSelfCgroup: "0::/init.scope",
						procMounts:     fsContainerCgroupV2[procMounts],
						sysCgroupType:  "domain",

						filepath.Join(root, cgroupV2MemoryMaxBytes):        rootMax,
						filepath.Join(root, cgroupV2MemoryUsageBytes):      strconv.FormatInt(rootUsed, 10),
						filepath.Join(root, cgroupV2MemoryStat):            "inactive_file 0",
						filepath.Join(initScope, cgroupV2MemoryMaxBytes):   initScopeMax,
						filepath.Join(initScope, cgroupV2MemoryUsageBytes): strconv.FormatInt(initScopeUsed, 10),
						filepath.Join(initScope, cgroupV2MemoryStat):       "inactive_file 0",
						filepath.Join(nested, cgroupV2MemoryMaxBytes):      "max",
						filepath.Join(nested, cgroupV2MemoryUsageBytes):    strconv.FormatInt(rootUsed-initScopeUsed, 10),
						filepath.Join(nested, cgroupV2MemoryStat):          "inactive_file 0",
					})
				}

				// cpuFS sets cpu.max on the root and /init.scope. An empty
				// initScopeMax leaves out /init.scope's cpu.max.
				cpuFS := func(t *testing.T, rootMax, initScopeMax string) afero.Fs {
					t.Helper()
					files := map[string]string{
						procOneCgroup:  "0::/init.scope",
						procSelfCgroup: "0::/init.scope",
						procMounts:     fsContainerCgroupV2[procMounts],
						sysCgroupType:  "domain",

						filepath.Join(root, cgroupV2CPUMax):       rootMax,
						filepath.Join(root, cgroupV2CPUStat):      "usage_usec 0",
						filepath.Join(initScope, cgroupV2CPUMax):  initScopeMax,
						filepath.Join(initScope, cgroupV2CPUStat): "usage_usec 0",
						filepath.Join(nested, cgroupV2CPUMax):     "max 100000",
						filepath.Join(nested, cgroupV2CPUStat):    "usage_usec 0",
					}
					if initScopeMax == "" {
						delete(files, filepath.Join(initScope, cgroupV2CPUMax))
					}
					return initFS(t, files)
				}

				// sampleCPU makes /init.scope use initScopeUs and the nested
				// container use nestedUs during the sample interval.
				sampleCPU := func(t *testing.T, fs afero.Fs, initScopeUs, nestedUs int64) func(time.Duration) {
					return func(time.Duration) {
						mungeFS(t, fs, filepath.Join(root, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", initScopeUs+nestedUs))
						mungeFS(t, fs, filepath.Join(initScope, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", initScopeUs))
						mungeFS(t, fs, filepath.Join(nested, cgroupV2CPUStat), fmt.Sprintf("usage_usec %d", nestedUs))
					}
				}

				t.Run("Memory/RootLimit", func(t *testing.T) {
					t.Parallel()

					// Only the root sets a limit. Usage includes the nested
					// container.
					//
					// HostRootMount/Memory/UsageFromLimitOwner has the same
					// limits and usage, and the same result.
					fs := memoryFS(t, strconv.Itoa(gib), "max", 850*mib, 10*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(850*mib), mem.Used)
					require.NotNil(t, mem.Total)
					assert.Equal(t, float64(gib), *mem.Total)
				})

				t.Run("Memory/RootAndInitScopeLimits", func(t *testing.T) {
					t.Parallel()

					// /init.scope uses 550 of its 600 MiB, but its limit is
					// ignored: the root's limit and usage are reported.
					//
					// HostRootMount/Memory/NearestLimitHitFirst has the same
					// limits and usage but reports
					// /init.scope's 550 of 600 MiB.
					fs := memoryFS(t, strconv.Itoa(gib), strconv.Itoa(600*mib), 624*mib, 550*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(624*mib), mem.Used)
					require.NotNil(t, mem.Total)
					assert.Equal(t, float64(gib), *mem.Total)
				})

				t.Run("Memory/InitScopeLimitOnly", func(t *testing.T) {
					t.Parallel()

					// A limit on /init.scope alone is ignored, so there is no
					// limit to report.
					fs := memoryFS(t, "max", strconv.Itoa(600*mib), 850*mib, 10*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(850*mib), mem.Used)
					assert.Nil(t, mem.Total)
				})

				t.Run("Memory/NoLimit", func(t *testing.T) {
					t.Parallel()

					// No cgroup sets a limit. Usage includes the nested
					// container.
					fs := memoryFS(t, "max", "max", 850*mib, 10*mib)
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(850*mib), mem.Used)
					assert.Nil(t, mem.Total)
				})

				t.Run("Memory/ProcessAtRoot", func(t *testing.T) {
					t.Parallel()

					// The process runs in the root, as in a plain Docker
					// container or a Kubernetes pod.
					fs := initFS(t, map[string]string{
						procOneCgroup:  "0::/",
						procSelfCgroup: "0::/",
						procMounts:     fsContainerCgroupV2[procMounts],
						sysCgroupType:  "domain",

						filepath.Join(root, cgroupV2MemoryMaxBytes):   strconv.Itoa(gib),
						filepath.Join(root, cgroupV2MemoryUsageBytes): strconv.Itoa(850 * mib),
						filepath.Join(root, cgroupV2MemoryStat):       "inactive_file 0",
					})
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					mem, err := s.ContainerMemory(PrefixDefault)
					require.NoError(t, err)
					require.NotNil(t, mem)
					assert.Equal(t, float64(850*mib), mem.Used)
					require.NotNil(t, mem.Total)
					assert.Equal(t, float64(gib), *mem.Total)
				})

				t.Run("Memory/NoMemoryController", func(t *testing.T) {
					t.Parallel()

					// The memory controller is off, so no cgroup has memory
					// usage files and ContainerMemory returns an error.
					fs := initFS(t, map[string]string{
						procOneCgroup:  "0::/init.scope",
						procSelfCgroup: "0::/init.scope",
						procMounts:     fsContainerCgroupV2[procMounts],
						sysCgroupType:  "domain",

						filepath.Join(root, cgroupV2CPUStat):      "usage_usec 0",
						filepath.Join(initScope, cgroupV2CPUStat): "usage_usec 0",
					})
					s, err := New(WithFS(fs), withNoWait, withIsCgroupV2(true))
					require.NoError(t, err)

					_, err = s.ContainerMemory(PrefixDefault)
					assert.ErrorIs(t, err, os.ErrNotExist)
				})

				t.Run("CPU/NoLimit", func(t *testing.T) {
					t.Parallel()

					// No cgroup sets a quota. Usage includes the nested
					// container.
					fs := cpuFS(t, "max 100000", "max 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 150000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.51, cpu.Used)
					assert.Nil(t, cpu.Total)
				})

				t.Run("CPU/RootLimit", func(t *testing.T) {
					t.Parallel()

					// Only the root sets a quota. Usage includes the nested
					// container.
					//
					// HostRootMount/CPU/UsageFromLimitOwner has the same limits
					// and usage, and the same result.
					fs := cpuFS(t, "200000 100000", "max 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 150000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.51, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 2.0, *cpu.Total)
				})

				t.Run("CPU/InitScopeQuotaOnly", func(t *testing.T) {
					t.Parallel()

					// Only /init.scope sets a quota, like envbox's copy of the
					// outer container's quota when CODER_CPUS is unset. Usage
					// includes the nested container.
					fs := cpuFS(t, "max 100000", "100000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 90000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 0.91, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.0, *cpu.Total)
				})

				t.Run("CPU/TighterInitScopeQuota", func(t *testing.T) {
					t.Parallel()

					// The root has 2 cores and /init.scope 1.5, like envbox
					// with CODER_CPUS=2 and a 1.5-core outer quota. The
					// smaller quota is reported, with usage of the whole
					// container.
					//
					// HostRootMount/CPU/NearestLimitHitFirst has the same
					// limits and usage but reports
					// /init.scope's 1.4 of 1.5 cores.
					fs := cpuFS(t, "200000 100000", "150000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 140000, 10000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.5, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.5, *cpu.Total)
				})

				t.Run("CPU/TighterInitScopeQuotaExceeded", func(t *testing.T) {
					t.Parallel()

					// As in TighterInitScopeQuota, but the nested container
					// uses 1.8 cores, which envbox's outer limit would not
					// allow. A quota that covers only /init.scope lets Used
					// exceed Total.
					//
					// HostRootMount/CPU/AncestorLimitHitFirst has the same
					// limits and usage but reports the workspace's 1.81 of 2
					// cores.
					fs := cpuFS(t, "200000 100000", "150000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 180000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.81, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.5, *cpu.Total)
				})

				t.Run("CPU/LooserInitScopeQuota", func(t *testing.T) {
					t.Parallel()

					// /init.scope's quota is looser than the root's, so the
					// root's is reported.
					fs := cpuFS(t, "150000 100000", "200000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 100000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.01, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.5, *cpu.Total)
				})

				t.Run("CPU/DifferentPeriods", func(t *testing.T) {
					t.Parallel()

					// The root allows 2 cores with a 50ms period and
					// /init.scope 1.5 cores with a 100ms period. Quotas are
					// compared in cores, so /init.scope's is reported, and
					// usage is converted with its period.
					fs := cpuFS(t, "100000 50000", "150000 100000")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 140000, 10000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.5, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.5, *cpu.Total)
				})

				t.Run("CPU/NoCPUMaxInInitScope", func(t *testing.T) {
					t.Parallel()

					// /init.scope has no cpu.max, as with sysbox on RKE2 (#27).
					fs := cpuFS(t, "200000 100000", "")
					s, err := New(WithFS(fs), withWait(sampleCPU(t, fs, 1000, 150000)), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.51, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 2.0, *cpu.Total)
				})

				t.Run("CPU/ProcessAtRoot", func(t *testing.T) {
					t.Parallel()

					// The process runs in the root, as in a plain Docker
					// container or a Kubernetes pod.
					fs := initFS(t, map[string]string{
						procOneCgroup:  "0::/",
						procSelfCgroup: "0::/",
						procMounts:     fsContainerCgroupV2[procMounts],
						sysCgroupType:  "domain",

						filepath.Join(root, cgroupV2CPUMax):  "200000 100000",
						filepath.Join(root, cgroupV2CPUStat): "usage_usec 0",
					})
					fakeWait := func(time.Duration) {
						mungeFS(t, fs, filepath.Join(root, cgroupV2CPUStat), "usage_usec 150000")
					}
					s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.5, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 2.0, *cpu.Total)
				})

				t.Run("CPU/DeeperQuotaIgnored", func(t *testing.T) {
					t.Parallel()

					// The process runs in a systemd unit two levels below the
					// root, with CPUQuota=50%, as when the agent runs as a
					// systemd service. That quota caps only the unit, not the
					// whole container, so it is ignored. /system.slice, the
					// root's child on the path, has 1.5 cores and the root 2,
					// so /system.slice's quota is reported.
					systemSlice := filepath.Join(root, "system.slice")
					agentService := filepath.Join(systemSlice, "coder-agent.service")
					fs := initFS(t, map[string]string{
						procOneCgroup:  "0::/init.scope",
						procSelfCgroup: "0::/system.slice/coder-agent.service",
						procMounts:     fsContainerCgroupV2[procMounts],
						sysCgroupType:  "domain",

						filepath.Join(root, cgroupV2CPUMax):          "200000 100000",
						filepath.Join(root, cgroupV2CPUStat):         "usage_usec 0",
						filepath.Join(systemSlice, cgroupV2CPUMax):   "150000 100000",
						filepath.Join(systemSlice, cgroupV2CPUStat):  "usage_usec 0",
						filepath.Join(agentService, cgroupV2CPUMax):  "50000 100000",
						filepath.Join(agentService, cgroupV2CPUStat): "usage_usec 0",
					})
					fakeWait := func(time.Duration) {
						mungeFS(t, fs, filepath.Join(root, cgroupV2CPUStat), "usage_usec 151000")
						mungeFS(t, fs, filepath.Join(systemSlice, cgroupV2CPUStat), "usage_usec 1000")
						mungeFS(t, fs, filepath.Join(agentService, cgroupV2CPUStat), "usage_usec 1000")
					}
					s, err := New(WithFS(fs), withWait(fakeWait), withIsCgroupV2(true))
					require.NoError(t, err)

					cpu, err := s.ContainerCPU()
					require.NoError(t, err)
					require.NotNil(t, cpu)
					assert.Equal(t, 1.51, cpu.Used)
					require.NotNil(t, cpu.Total)
					assert.Equal(t, 1.5, *cpu.Total)
				})
			})
		})
	})
}

func TestCgroupV2Detection(t *testing.T) {
	t.Parallel()

	hostIsCgroupV2 := os.Getenv("CLISTAT_IS_CGROUPV2") == "yes"

	tests := []struct {
		name string
		fs   afero.Fs
	}{
		{
			name: "OsFs",
			fs:   afero.NewOsFs(),
		},
		{
			name: "OsFs/ReadOnly",
			fs:   afero.NewReadOnlyFs(afero.NewOsFs()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s, err := New(WithFS(tt.fs))
			require.NoError(t, err)

			isCgroupV2 := s.cgroupV2Detector(s.fs)
			assert.Equal(t, hostIsCgroupV2, isCgroupV2)
		})
	}
}

// Not parallel: InContainer/ContainerCPU samples the container's real
// CPU usage, and tests running at the same time can push a container
// with a CPU limit over its quota during the sample, so Used reads
// above Total.
//
//nolint:paralleltest
func TestIsContainerized(t *testing.T) {
	t.Run("IsCorrectlyDetected", func(t *testing.T) {
		t.Parallel()

		s, err := New(WithFS(afero.NewOsFs()))
		require.NoError(t, err)
		isContainer, err := s.IsContainerized()
		require.NoError(t, err)

		if os.Getenv("CLISTAT_IS_CONTAINERIZED") == "yes" {
			assert.True(t, isContainer, "Expected to be detected as running in a container")
		} else {
			assert.False(t, isContainer, "Expected to be detected as not running in a container")
		}
	})

	t.Run("InContainer", func(t *testing.T) {
		t.Parallel()

		if os.Getenv("CLISTAT_IS_CONTAINERIZED") != "yes" {
			t.Skip("Skipping test - CLISTAT_IS_CONTAINERIZED is not set to 'yes'")
		}

		t.Run("ContainerMemory", func(t *testing.T) {
			t.Parallel()

			fs := afero.NewOsFs()
			s, err := New(WithFS(fs))
			require.NoError(t, err)

			mem, err := s.ContainerMemory(PrefixDefault)
			require.NoError(t, err)
			require.NotNil(t, mem)
			assert.NotZero(t, mem.Used, "Container memory usage should be non-zero")

			hasMemoryLimit := os.Getenv("CLISTAT_HAS_MEMORY_LIMIT") == "yes"
			if hasMemoryLimit {
				require.NotNil(t, mem.Total, "Container should have memory limit")
				assert.NotZero(t, *mem.Total, "Container total memory should be non-zero")
				assert.True(t, *mem.Total > mem.Used, "Container total memory should be greater than used memory")
			} else {
				assert.Nil(t, mem.Total, "Container should not have memory limit")
			}
		})

		t.Run("ContainerCPU", func(t *testing.T) {
			t.Parallel()

			fs := afero.NewOsFs()
			s, err := New(WithFS(fs))
			require.NoError(t, err)

			cpu, err := s.ContainerCPU()
			require.NoError(t, err)
			require.NotNil(t, cpu)
			assert.NotZero(t, cpu.Used, "Container CPU usage should be non-zero")

			hasCPULimit := os.Getenv("CLISTAT_HAS_CPU_LIMIT") == "yes"
			if hasCPULimit {
				require.NotNil(t, cpu.Total, "Container should have CPU limit")
				assert.NotZero(t, *cpu.Total, "Container total CPU should be non-zero")
				assert.True(t, *cpu.Total > cpu.Used, "Container total CPU should be greater than used CPU")
			} else {
				assert.Nil(t, cpu.Total, "Container should not have CPU limit")
			}
		})
	})

	for _, tt := range []struct {
		Name     string
		FS       map[string]string
		Expected bool
		Error    string
	}{
		{
			Name:     "Empty",
			FS:       map[string]string{},
			Expected: false,
			Error:    "",
		},
		{
			Name:     "BareMetal",
			FS:       fsHostOnly,
			Expected: false,
			Error:    "",
		},
		{
			Name:     "Docker",
			FS:       fsContainerCgroupV1,
			Expected: true,
			Error:    "",
		},
		{
			Name:     "Sysbox",
			FS:       fsContainerSysbox,
			Expected: true,
			Error:    "",
		},
		{
			Name:     "Docker (Cgroupns=private)",
			FS:       fsContainerCgroupV2PrivateCgroupns,
			Expected: true,
			Error:    "",
		},
	} {
		tt := tt
		t.Run(tt.Name, func(t *testing.T) {
			t.Parallel()

			fs := initFS(t, tt.FS)
			s, err := New(WithFS(fs))
			require.NoError(t, err)

			actual, err := s.IsContainerized()
			if tt.Error == "" {
				assert.NoError(t, err)
				assert.Equal(t, tt.Expected, actual)
			} else {
				assert.ErrorContains(t, err, tt.Error)
				assert.False(t, actual)
			}
		})
	}
}

func TestCPUTotal(t *testing.T) {
	t.Parallel()

	expectedCPUCountString := os.Getenv("CLISTAT_CPU_COUNT")
	if expectedCPUCountString == "" {
		t.Skip("Skipping test - CLISTAT_CPU_COUNT not set")
	}

	expectedCPUCount, err := strconv.Atoi(expectedCPUCountString)
	require.NoError(t, err)

	s, err := New()
	require.NoError(t, err)

	cpu, err := s.HostCPU()
	require.NoError(t, err)
	require.NotNil(t, cpu.Total)
	require.Equal(t, expectedCPUCount, int(*cpu.Total))
}

// helper function for initializing a fs
func initFS(t testing.TB, m map[string]string) afero.Fs {
	t.Helper()
	fs := afero.NewMemMapFs()
	for k, v := range m {
		mungeFS(t, fs, k, v)
	}
	return fs
}

// helper function for writing v to fs under path k
func mungeFS(t testing.TB, fs afero.Fs, k, v string) {
	t.Helper()
	require.NoError(t, afero.WriteFile(fs, k, []byte(v+"\n"), 0o600))
}

var (
	fsHostOnly = map[string]string{
		procOneCgroup:  "0::/",
		procSelfCgroup: "0::/",
		procMounts:     "/dev/sda1 / ext4 rw,relatime 0 0",
	}
	fsContainerSysbox = map[string]string{
		procOneCgroup:  "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procSelfCgroup: "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
sysboxfs /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		cgroupV2CPUMax:  "250000 100000",
		cgroupV2CPUStat: "usage_usec 0",
	}

	cgroupV2Path        = "/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f"
	fsContainerCgroupV2 = map[string]string{
		procOneCgroup:  fmt.Sprintf("0::%s", cgroupV2Path),
		procSelfCgroup: fmt.Sprintf("0::%s", cgroupV2Path),
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,

		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUMax):           "250000 100000",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2MemoryMaxBytes):   "1073741824",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2MemoryUsageBytes): "536870912",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2MemoryStat):       "inactive_file 268435456",
	}
	fsContainerCgroupV2NoLimit = map[string]string{
		procOneCgroup:  fmt.Sprintf("0::%s", cgroupV2Path),
		procSelfCgroup: fmt.Sprintf("0::%s", cgroupV2Path),
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUMax):           "max 100000",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2MemoryMaxBytes):   "max",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2MemoryUsageBytes): "536870912",
		filepath.Join(cgroupRootPath, cgroupV2Path, cgroupV2MemoryStat):       "inactive_file 268435456",
	}
	fsContainerCgroupV2PrivateCgroupns = map[string]string{
		procOneCgroup:  "0::/",
		procSelfCgroup: "0::/",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		sysCgroupType: "domain",
	}
	// The Kubernetes fixtures model a host-root mount, as in a privileged
	// pod on containerd: the pod's cgroup is a kubepods path below the
	// host's root cgroup, and /sys/fs/cgroup has no cgroup.type.
	fsContainerCgroupV2KubernetesPath = "kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod.slice"
	fsContainerCgroupV2Kubernetes     = map[string]string{
		procOneCgroup:  fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procSelfCgroup: fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,

		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUMax):         "max 100000",
		filepath.Join(cgroupRootPath, "kubepods.slice/kubepods-burstable.slice", cgroupV2CPUMax): "max 100000",
		filepath.Join(cgroupRootPath, "kubepods.slice/", cgroupV2CPUMax):                         "max 100000",
		// cpu.max purposefully missing at the root cgroup

		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryMaxBytes):         "max",
		filepath.Join(cgroupRootPath, "kubepods.slice/kubepods-burstable.slice", cgroupV2MemoryMaxBytes): "max",
		filepath.Join(cgroupRootPath, "kubepods.slice/", cgroupV2MemoryMaxBytes):                         "max",
		// memory.max purposefully missing at the root cgroup

		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryUsageBytes): "536870912",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryStat):       "inactive_file 268435456",
	}
	fsContainerCgroupV2KubernetesWithLimits = map[string]string{
		procOneCgroup:  fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procSelfCgroup: fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,

		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUMax):           "250000 100000",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryMaxBytes):   "1073741824",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryStat):       "inactive_file 268435456",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryUsageBytes): "536870912",
	}
	// fsContainerCgroupV2InitScope simulates RKE2/sysbox environment where
	// the cgroup path is /init.scope and cpu.max does not exist at that level
	// but does exist at the root cgroup. This tests the parent fallback logic.
	// The root is the sysbox container's cgroup, so usage is read there.
	fsContainerCgroupV2InitScope = map[string]string{
		procOneCgroup:  "0::/",
		procSelfCgroup: "0::/init.scope",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0
sysboxfs /proc/sys sysboxfs rw,nosuid,nodev,noexec,relatime 0 0`,
		sysCgroupType: "domain",

		// cpu.max purposefully missing at /init.scope level
		filepath.Join(cgroupRootPath, cgroupV2CPUMax):                         "max 100000",
		filepath.Join(cgroupRootPath, cgroupV2CPUStat):                        "usage_usec 0",
		filepath.Join(cgroupRootPath, cgroupV2MemoryStat):                     "inactive_file 268435456",
		filepath.Join(cgroupRootPath, cgroupV2MemoryUsageBytes):               "536870912",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2MemoryMaxBytes):   "max",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2MemoryStat):       "inactive_file 268435456",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2MemoryUsageBytes): "536870912",
	}
	// fsContainerCgroupV2InitScopeNoCPUMax simulates a scenario where cpu.max
	// doesn't exist at any level in the hierarchy. Tests the default period fallback.
	fsContainerCgroupV2InitScopeNoCPUMax = map[string]string{
		procOneCgroup:  "0::/",
		procSelfCgroup: "0::/init.scope",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0
sysboxfs /proc/sys sysboxfs rw,nosuid,nodev,noexec,relatime 0 0`,
		sysCgroupType: "domain",

		// cpu.max purposefully missing at all levels to test default period
		filepath.Join(cgroupRootPath, cgroupV2CPUStat):                        "usage_usec 0",
		filepath.Join(cgroupRootPath, cgroupV2MemoryStat):                     "inactive_file 268435456",
		filepath.Join(cgroupRootPath, cgroupV2MemoryUsageBytes):               "536870912",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2MemoryMaxBytes):   "max",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2MemoryStat):       "inactive_file 268435456",
		filepath.Join(cgroupRootPath, "init.scope", cgroupV2MemoryUsageBytes): "536870912",
	}
	// Variant where child has memory.stat but NOT memory.current (should inherit from root)
	fsContainerCgroupV2KubernetesMissingMemoryCurrent = map[string]string{
		procOneCgroup:  fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procSelfCgroup: fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,

		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUMax):         "max 100000",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat):        "usage_usec 0",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryMaxBytes): "max",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryStat):     "inactive_file 268435456",
		// memory.current purposefully missing at child - should inherit from a parent
		filepath.Join(cgroupRootPath, "kubepods.slice", cgroupV2MemoryUsageBytes): "536870912",
	}
	// Variant where child has memory.current but NOT memory.stat (should inherit from root)
	fsContainerCgroupV2KubernetesMissingMemoryStat = map[string]string{
		procOneCgroup:  fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procSelfCgroup: fmt.Sprintf("0::%s", fsContainerCgroupV2KubernetesPath),
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,

		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUMax):           "max 100000",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2CPUStat):          "usage_usec 0",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryMaxBytes):   "max",
		filepath.Join(cgroupRootPath, fsContainerCgroupV2KubernetesPath, cgroupV2MemoryUsageBytes): "536870912",
		// memory.stat purposefully missing at child - should inherit from root
		filepath.Join(cgroupRootPath, cgroupV2MemoryStat): "inactive_file 268435456",
	}
	fsContainerCgroupV1 = map[string]string{
		procOneCgroup:  "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procSelfCgroup: "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		cgroupV1CPUAcctUsage:        "0",
		cgroupV1CFSQuotaUs:          "250000",
		cgroupV1CFSPeriodUs:         "100000",
		cgroupV1MemoryMaxUsageBytes: "1073741824",
		cgroupV1MemoryUsageBytes:    "536870912",
		cgroupV1MemoryStat:          "total_inactive_file 268435456",
	}
	fsContainerCgroupV1NoLimit = map[string]string{
		procOneCgroup:  "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procSelfCgroup: "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		cgroupV1CPUAcctUsage:        "0",
		cgroupV1CFSQuotaUs:          "-1",
		cgroupV1CFSPeriodUs:         "100000",
		cgroupV1MemoryMaxUsageBytes: "max", // I have never seen this in the wild
		cgroupV1MemoryUsageBytes:    "536870912",
		cgroupV1MemoryStat:          "total_inactive_file 268435456",
	}
	fsContainerCgroupV1DockerNoMemoryLimit = map[string]string{
		procOneCgroup:  "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procSelfCgroup: "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		cgroupV1CPUAcctUsage:        "0",
		cgroupV1CFSQuotaUs:          "-1",
		cgroupV1CFSPeriodUs:         "100000",
		cgroupV1MemoryMaxUsageBytes: "9223372036854771712",
		cgroupV1MemoryUsageBytes:    "536870912",
		cgroupV1MemoryStat:          "total_inactive_file 268435456",
	}
	fsContainerCgroupV1AltPath = map[string]string{
		procOneCgroup:  "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procSelfCgroup: "0::/docker/aa86ac98959eeedeae0ecb6e0c9ddd8ae8b97a9d0fdccccf7ea7a474f4e0bb1f",
		procMounts: `overlay / overlay rw,relatime,lowerdir=/some/path:/some/path,upperdir=/some/path:/some/path,workdir=/some/path:/some/path 0 0
proc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0`,
		"/sys/fs/cgroup/cpuacct/cpuacct.usage": "0",
		"/sys/fs/cgroup/cpu/cpu.cfs_quota_us":  "250000",
		"/sys/fs/cgroup/cpu/cpu.cfs_period_us": "100000",
		cgroupV1MemoryMaxUsageBytes:            "1073741824",
		cgroupV1MemoryUsageBytes:               "536870912",
		cgroupV1MemoryStat:                     "total_inactive_file 268435456",
	}
)
