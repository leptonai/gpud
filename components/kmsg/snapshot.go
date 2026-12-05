package kmsg

import (
	"context"

	"github.com/dsx-ai-factory/health-validation/collect/observation"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

func ReadMessages(ctx context.Context) ([]rawkmsg.Message, error) {
	return ReadMessagesWithOptions(ctx)
}

func ReadMessagesWithOptions(ctx context.Context, opts ...rawkmsg.OpOption) ([]rawkmsg.Message, error) {
	batch, err := snapshot(ctx)
	if err != nil {
		return nil, err
	}
	records, err := Messages(batch)
	accept := rawkmsg.NewMessageFilter(opts...)
	messages := make([]rawkmsg.Message, 0, len(records))
	for _, record := range records {
		if accept(record) {
			messages = append(messages, record)
		}
	}
	return messages, err
}

// snapshot measures the full retained kernel ring independently of the smaller stream window.
func snapshot(ctx context.Context) (*observation.ObservationBatch, error) {
	if err := checkKernelPath(); err != nil {
		return nil, err
	}
	sensor, err := newSensor(nil)
	if err != nil {
		return nil, err
	}
	return Measure(ctx, sensor)
}
