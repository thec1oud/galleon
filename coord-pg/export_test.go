package coordpg

import (
	"context"
	"time"
)

// WithListenCheck sets how often an idle listener's connection is checked.
func WithListenCheck(d time.Duration) Option { return func(b *Backend) { b.listenCheck = d } }

// Prune prunes now, rather than at the sweeper's next turn.
func (b *Backend) Prune(ctx context.Context) error { return b.prune(ctx) }
