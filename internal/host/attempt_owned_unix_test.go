//go:build unix

package host

import (
	"slices"
	"strconv"
	"testing"
)

const aorRoot = 100

// aorProc returns a sampled process in group aorRoot.
func aorProc(pid, ppid int, env EnvState) ProcInfo {
	return ProcInfo{PID: pid, PPID: ppid, PGID: aorRoot, Command: "cmd" + strconv.Itoa(pid), Env: env}
}

// aorAll indexes procs by pid.
func aorAll(procs ...ProcInfo) map[int]ProcInfo {
	all := map[int]ProcInfo{}
	for _, p := range procs {
		all[p.PID] = p
	}
	return all
}

func TestAttemptOwnedKeepsOnlyProcessesOfTheAttempt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		procs []ProcInfo // the sampled group members
		other []ProcInfo // processes outside the group, visible to the parent walk
		want  []Leftover
	}{
		{
			name:  "marked process is kept as marker",
			procs: []ProcInfo{aorProc(200, 1, EnvMarked)},
			want:  []Leftover{{PID: 200, Command: "cmd200", Found: "marker"}},
		},
		{
			name:  "hidden child of the root is kept as parent",
			procs: []ProcInfo{aorProc(201, aorRoot, EnvHidden)},
			other: []ProcInfo{aorProc(aorRoot, 1, EnvUnmarked)},
			want:  []Leftover{{PID: 201, Command: "cmd201", Found: "parent"}},
		},
		{
			name:  "hidden grandchild of the root that has exited is kept as parent",
			procs: []ProcInfo{aorProc(202, 150, EnvHidden)},
			other: []ProcInfo{aorProc(150, aorRoot, EnvHidden)},
			want:  []Leftover{{PID: 202, Command: "cmd202", Found: "parent"}},
		},
		{
			name:  "hidden process under a marked ancestor is kept as parent",
			procs: []ProcInfo{aorProc(203, 151, EnvHidden)},
			other: []ProcInfo{aorProc(151, 152, EnvHidden), aorProc(152, 1, EnvMarked)},
			want:  []Leftover{{PID: 203, Command: "cmd203", Found: "parent"}},
		},
		{
			name:  "hidden process whose chain ends at pid 1 is left out",
			procs: []ProcInfo{aorProc(204, 153, EnvHidden)},
			other: []ProcInfo{aorProc(153, 1, EnvUnmarked)},
			want:  []Leftover{},
		},
		{
			name:  "hidden process reparented to pid 1 is left out",
			procs: []ProcInfo{aorProc(205, 1, EnvHidden)},
			want:  []Leftover{},
		},
		{
			name:  "hidden process whose chain ends at an unknown pid is left out",
			procs: []ProcInfo{aorProc(206, 154, EnvHidden)},
			other: []ProcInfo{aorProc(154, 999, EnvHidden)},
			want:  []Leftover{},
		},
		{
			name:  "unmarked child of the root is left out",
			procs: []ProcInfo{aorProc(207, aorRoot, EnvUnmarked)},
			other: []ProcInfo{aorProc(aorRoot, 1, EnvMarked)},
			want:  []Leftover{},
		},
		{
			name:  "unmarked child of a marked process is left out",
			procs: []ProcInfo{aorProc(208, 155, EnvUnmarked)},
			other: []ProcInfo{aorProc(155, 1, EnvMarked)},
			want:  []Leftover{},
		},
		{
			name: "recycled group id with an unrelated unmarked process is left out",
			procs: []ProcInfo{
				{PID: 209, PPID: 300, PGID: aorRoot, Command: "cmd209", Env: EnvUnmarked},
			},
			other: []ProcInfo{aorProc(300, 1, EnvUnmarked)},
			want:  []Leftover{},
		},
		{
			name: "recycled group id with an unrelated hidden process is left out",
			procs: []ProcInfo{
				{PID: aorRoot, PPID: 400, PGID: aorRoot, Command: "cmd100", Env: EnvUnmarked},
				{PID: 210, PPID: 401, PGID: aorRoot, Command: "cmd210", Env: EnvHidden},
			},
			other: []ProcInfo{aorProc(401, 400, EnvHidden), aorProc(400, 1, EnvUnmarked)},
			want:  []Leftover{},
		},
		{
			name:  "ppid cycle ends the walk and the process is left out",
			procs: []ProcInfo{aorProc(211, 156, EnvHidden)},
			other: []ProcInfo{aorProc(156, 157, EnvHidden), aorProc(157, 156, EnvHidden)},
			want:  []Leftover{},
		},
		{
			name:  "process that is its own parent is left out",
			procs: []ProcInfo{aorProc(212, 212, EnvHidden)},
			want:  []Leftover{},
		},
		{
			name: "only the attempt's members of a mixed group are kept, in sample order",
			procs: []ProcInfo{
				aorProc(220, aorRoot, EnvHidden),
				aorProc(221, aorRoot, EnvUnmarked),
				aorProc(222, 1, EnvMarked),
				aorProc(223, 1, EnvHidden),
			},
			want: []Leftover{
				{PID: 220, Command: "cmd220", Found: "parent"},
				{PID: 222, Command: "cmd222", Found: "marker"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			all := aorAll(append(slices.Clone(tt.procs), tt.other...)...)
			got := attemptOwned(tt.procs, all, aorRoot)
			if !slices.Equal(got, tt.want) {
				t.Errorf("attemptOwned = %+v, want %+v", got, tt.want)
			}
		})
	}
}
