package xid

import (
	"context"

	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/pkg/kmsg"
)

func readKernelMessages(ctx context.Context) ([]kmsg.Message, error) {
	return componentkmsg.ReadMessagesWithOptions(ctx, kmsg.WithExactDedupMatch(isSensorRecoveryMessage))
}
