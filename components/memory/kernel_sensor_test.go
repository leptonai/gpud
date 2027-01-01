// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/pkg/eventstore"
	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestKernelSensorShimPreservesMultirecordOOM(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	var consume func(context.Context, rawkmsg.Message)
	syncer, err := componentkmsg.NewSyncer(t.Context(), bucket, func(_ context.Context, callback func(context.Context, rawkmsg.Message), _ func()) (func(), error) {
		consume = callback
		return func() {}, nil
	}, createMatchFunc())
	require.NoError(t, err)
	at := time.Date(2026, 10, 29, 1, 0, 0, 0, time.UTC)
	// Each line arrives separately, including a continuation
	// that is not itself an OOM start. The component owns reconstruction state.
	for i, line := range []string{
		"apache2 invoked oom-killer: gfp_mask=0x201d2, order=0, oomkilladj=0",
		"Task in /docker/container456 killed as a result of limit of /docker/container456",
		"Killed process 9876 (apache2)",
	} {
		consume(t.Context(), rawkmsg.Message{BootID: "boot", SequenceNumber: i, Timestamp: metav1.NewTime(at), Priority: 6, Message: line})
	}
	syncer.Close()
	events, err := bucket.Get(t.Context(), time.Unix(0, 0))
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, OOMEventName, events[0].Name)
	assert.Equal(t, "OOM encountered, victim process: apache2, pid: 9876", events[0].Message)
	assert.Equal(t, string(apiv1.EventTypeWarning), events[0].Type)
	assert.True(t, at.Equal(events[0].Time))
}
