// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
)

func TestSendRequest_ConstructionErrors(t *testing.T) {
	const endpoint = "https://example.com/api/v1/login"

	t.Run("marshal error", func(t *testing.T) {
		mockey.PatchConvey("marshal failure is wrapped", t, func() {
			sentinel := errors.New("marshal failed")
			mockey.Mock(json.Marshal).To(func(any) ([]byte, error) {
				return nil, sentinel
			}).Build()

			resp, err := sendRequest(context.Background(), endpoint, apiv1.LoginRequest{}, "", "")
			require.Nil(t, resp)
			require.Error(t, err)
			require.ErrorContains(t, err, "error marshaling login request")
			require.ErrorIs(t, err, sentinel)
		})
	})

	t.Run("nil context", func(t *testing.T) {
		resp, err := sendRequest(nil, endpoint, apiv1.LoginRequest{}, "", "") //nolint:staticcheck // Intentionally exercise the nil context error path.
		require.Nil(t, resp)
		require.Error(t, err)
		require.ErrorContains(t, err, "error creating request")
		require.ErrorContains(t, err, "nil Context")
	})
}

func TestSendRequest_ExplicitEmptyNodeLabelsUsesRequestBody(t *testing.T) {
	mockey.PatchConvey("send request preserves explicit empty node labels", t, func() {
		mockey.Mock((*http.Client).Do).To(func(_ *http.Client, req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)

			assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
			assert.Contains(t, string(body), `"nodeLabels":{}`)

			respBody, err := json.Marshal(apiv1.LoginResponse{MachineID: "machine-123"})
			require.NoError(t, err)

			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(respBody))),
				Header:     make(http.Header),
			}, nil
		}).Build()

		resp, err := sendRequest(context.Background(), "https://example.com/api/v1/login", apiv1.LoginRequest{
			Token:      "token",
			NodeLabels: map[string]string{},
		}, "", "")
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "machine-123", resp.MachineID)
	})
}
