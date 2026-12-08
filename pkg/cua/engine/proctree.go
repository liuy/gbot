package engine

// Pure process-tree walks, port of process_selection.rs. Depth-first through
// the parent links (a stack frontier, upstream's frontier.pop()).

// DescendantsFromProcesses returns all transitive descendants of rootPID
// (root first, even when it is no longer alive).
func DescendantsFromProcesses(rootPID uint32, all []Process) []uint32 {
	result := []uint32{rootPID}
	frontier := []uint32{rootPID}
	for len(frontier) > 0 {
		parent := frontier[len(frontier)-1]
		frontier = frontier[:len(frontier)-1]
		for i := range all {
			p := &all[i]
			if p.ParentPID == parent && !containsPID(result, p.PID) {
				result = append(result, p.PID)
				frontier = append(frontier, p.PID)
			}
		}
	}
	return result
}

// RelatedProcessesFromProcesses is the launch receipt root and its
// transitive descendants, root first. Executable-name similarity does not
// establish launch ancestry, so the process name is never consulted.
func RelatedProcessesFromProcesses(rootPID uint32, all []Process) []uint32 {
	return DescendantsFromProcesses(rootPID, all)
}

func containsPID(pids []uint32, pid uint32) bool {
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}
