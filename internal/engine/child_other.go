//go:build !unix

package engine

import "os/exec"

// killTree has no process groups to work with here: only the child is killed,
// and WaitDelay ends the wait for whatever it started.
func killTree(*exec.Cmd) {}

func childCrashed(error) bool { return false }
