//go:build unix

package host

import "time"

// EnvState says what a process's environment shows about the attempt marker.
type EnvState int

const (
	EnvUnmarked EnvState = iota // environment readable, marker absent
	EnvMarked                   // environment readable, marker present
	EnvHidden                   // environment not readable, as macOS does for Apple platform binaries
)

// ProcInfo is one sampled process.
type ProcInfo struct {
	PID, PPID, PGID int
	Start           time.Time
	Command         string
	Env             EnvState
}

// attemptOwned returns, in the order of procs, the processes that belong to the attempt whose
// worker had pid rootPID. A process with the marker is kept with Found "marker". A process
// whose environment is hidden is kept with Found "parent" when it is rootPID or walking its
// parents through all reaches a marked process or rootPID before pid 1, an unknown pid or a
// cycle. A process with a readable environment and no marker is never kept: its group id may
// have been recycled by an unrelated process.
func attemptOwned(procs []ProcInfo, all map[int]ProcInfo, rootPID int) []Leftover {
	ls := []Leftover{}
	for _, p := range procs {
		switch p.Env {
		case EnvMarked:
			ls = append(ls, Leftover{PID: p.PID, Command: p.Command, Found: "marker"})
		case EnvHidden:
			if reachesAttempt(p, all, rootPID) {
				ls = append(ls, Leftover{PID: p.PID, Command: p.Command, Found: "parent"})
			}
		}
	}
	return ls
}

// reachesAttempt reports whether p is rootPID or one of its ancestors in all is rootPID or
// marked. The walk ends without a match at pid 1, an unknown pid or a pid seen before.
func reachesAttempt(p ProcInfo, all map[int]ProcInfo, rootPID int) bool {
	if p.PID == rootPID {
		return true
	}
	seen := map[int]bool{p.PID: true}
	for pid := p.PPID; ; {
		if pid == rootPID {
			return true
		}
		if pid <= 1 || seen[pid] {
			return false
		}
		seen[pid] = true
		q, ok := all[pid]
		if !ok {
			return false
		}
		if q.Env == EnvMarked {
			return true
		}
		pid = q.PPID
	}
}
