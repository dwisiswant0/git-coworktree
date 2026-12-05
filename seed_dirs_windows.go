package main

import (
	"context"
	"sync/atomic"
)

// cloneTops clones nothing: Windows has no directory clone. Every file is
// left for the per-file pass.
func (*seeder) cloneTops(_ context.Context, files []seedFile, _ *atomic.Bool) ([]string, []seedFile, error) {
	return nil, files, nil
}
