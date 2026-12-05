package components

import (
	"context"

	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
)

// NewKernelSyncer selects the kernel record source for this daemon.
// The caller supplies the same matcher and event policy in both modes.
func (g *GPUdInstance) NewKernelSyncer(ctx context.Context, match kmsg.MatchFunc, bucket eventstore.Bucket, opts ...kmsg.OpOption) (*kmsg.Syncer, error) {
	if g.ExperimentalHealthValidation {
		return componentkmsg.NewSyncer(ctx, bucket, g.KernelStream().Subscribe, match, opts...)
	}
	return kmsg.NewSyncer(ctx, match, bucket, opts...)
}
