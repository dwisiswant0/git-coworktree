package main

// newOpener opens the worktree whose root is dir through [os.Root].
func newOpener(dir string) (dirOpener, error) { //nolint:ireturn // The opener varies.
	return newRootOpener(dir)
}
