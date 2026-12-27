//go:build unix

package host

import (
	"slices"
	"testing"
)

// TestAttemptOwnedFindsAHiddenSleepChildThroughItsParent covers the process shapes of the
// group reap tests, sampled as ProcInfo, whatever the OS: a worker that started /bin/sleep
// and the sleep whose environment the sampler may or may not read.
func TestAttemptOwnedFindsAHiddenSleepChildThroughItsParent(t *testing.T) {
	t.Parallel()
	const root, child = 500, 501
	worker := func(env EnvState) ProcInfo {
		return ProcInfo{PID: root, PPID: 1, PGID: root, Command: "host.test", Env: env}
	}
	sleep := func(env EnvState) ProcInfo {
		return ProcInfo{PID: child, PPID: root, PGID: root, Command: "sleep", Env: env}
	}
	tests := []struct {
		name    string
		procs   []ProcInfo
		rootPID int
		want    []Leftover
	}{
		{
			name:    "hidden child of a marked parent is found as parent",
			procs:   []ProcInfo{worker(EnvMarked), sleep(EnvHidden)},
			rootPID: -1,
			want:    []Leftover{{PID: root, Command: "host.test", Found: "marker"}, {PID: child, Command: "sleep", Found: "parent"}},
		},
		{
			name:    "hidden child of an unmarked root is found as parent",
			procs:   []ProcInfo{worker(EnvUnmarked), sleep(EnvHidden)},
			rootPID: root,
			want:    []Leftover{{PID: child, Command: "sleep", Found: "parent"}},
		},
		{
			name:    "readable child of a marked parent is found by its marker",
			procs:   []ProcInfo{worker(EnvMarked), sleep(EnvMarked)},
			rootPID: -1,
			want:    []Leftover{{PID: root, Command: "host.test", Found: "marker"}, {PID: child, Command: "sleep", Found: "marker"}},
		},
		{
			name:    "readable unmarked child of an unmarked root is never found",
			procs:   []ProcInfo{worker(EnvUnmarked), sleep(EnvUnmarked)},
			rootPID: root,
			want:    []Leftover{},
		},
		{
			name:    "hidden child of an unmarked process that is not the root is never found",
			procs:   []ProcInfo{worker(EnvUnmarked), sleep(EnvHidden)},
			rootPID: -1,
			want:    []Leftover{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			all := map[int]ProcInfo{}
			for _, p := range tt.procs {
				all[p.PID] = p
			}
			if got := attemptOwned(tt.procs, all, tt.rootPID); !slices.Equal(got, tt.want) {
				t.Errorf("attemptOwned = %+v, want %+v", got, tt.want)
			}
		})
	}
}
