// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	pkgcustomplugins "github.com/leptonai/gpud/pkg/custom-plugins"
)

func TestPluginProfileDetachDoesNotRestartRepeatedly(t *testing.T) {
	for _, empty := range []pkgcustomplugins.Specs{nil, {}} {
		path := filepath.Join(t.TempDir(), "gpud.plugins.yaml")
		// A previous attachment makes the first detach a real change.
		_, err := pkgcustomplugins.SaveSpecs(path, pkgcustomplugins.Specs{{PluginName: "previous"}})
		require.NoError(t, err)
		s := &Session{savePluginSpecsFunc: func(_ context.Context, specs pkgcustomplugins.Specs) (bool, error) {
			return pkgcustomplugins.SaveSpecs(path, specs)
		}}
		resp := &Response{}
		require.NotNil(t, s.processSetPluginSpecs(context.Background(), resp, empty))
		require.Empty(t, resp.Error)
		// Session encodings can represent an empty profile as null or [].
		for _, specs := range []pkgcustomplugins.Specs{nil, {}, nil, {}} {
			resp = &Response{}
			require.Nil(t, s.processSetPluginSpecs(context.Background(), resp, specs))
			require.Empty(t, resp.Error)
		}
	}
}

// Test handling setPluginSpecs request
func TestHandleSetPluginSpecsRequest(t *testing.T) {
	session, registry, _, _, reader, writer := setupTestSessionWithoutFaultInjector()

	// A changed spec schedules a real daemon exit. Exercise the request and
	// response with an already-applied spec; the handler tests cover restart selection.
	var saved pkgcustomplugins.Specs
	session.savePluginSpecsFunc = func(_ context.Context, specs pkgcustomplugins.Specs) (bool, error) {
		saved = specs
		return false, nil
	}

	// Start the session in a separate goroutine
	go session.serve()
	defer close(reader)

	// Create plugin specs
	specs := pkgcustomplugins.Specs{
		{
			PluginName:        "test-plugin",
			PluginType:        pkgcustomplugins.SpecTypeComponent,
			HealthStatePlugin: &pkgcustomplugins.Plugin{},
		},
	}

	req := Request{
		Method:            "setPluginSpecs",
		CustomPluginSpecs: specs,
	}

	reqData, _ := json.Marshal(req)

	// Send the request
	reader <- Body{
		Data:  reqData,
		ReqID: "test-set-plugin-specs",
	}

	// Read the response
	var resp Body
	select {
	case resp = <-writer:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for response")
	}

	// Parse the response
	var response Response
	err := json.Unmarshal(resp.Data, &response)
	require.NoError(t, err)

	// Check the response
	require.Len(t, saved, 1)
	require.Equal(t, "test-plugin", saved[0].PluginName)
	assert.Equal(t, "test-set-plugin-specs", resp.ReqID)
	assert.Empty(t, response.Error)

	registry.AssertExpectations(t)
}

func TestHandleSetPluginSpecsRequestNilSaveFunc(t *testing.T) {
	session, _, _, _, reader, writer := setupTestSessionWithoutFaultInjector()

	// Don't set savePluginSpecsFunc (leave it nil)
	session.savePluginSpecsFunc = nil

	// Start the session in a separate goroutine
	go session.serve()
	defer close(reader)

	// Create plugin specs
	specs := pkgcustomplugins.Specs{
		{
			PluginName:        "test-plugin",
			PluginType:        pkgcustomplugins.SpecTypeComponent,
			HealthStatePlugin: &pkgcustomplugins.Plugin{},
		},
	}

	req := Request{
		Method:            "setPluginSpecs",
		CustomPluginSpecs: specs,
	}

	reqData, _ := json.Marshal(req)

	// Send the request
	reader <- Body{
		Data:  reqData,
		ReqID: "test-set-plugin-specs-nil-func",
	}

	// Read the response
	var resp Body
	select {
	case resp = <-writer:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for response")
	}

	// Parse the response
	var response Response
	err := json.Unmarshal(resp.Data, &response)
	require.NoError(t, err)

	// Check the response
	assert.Equal(t, "test-set-plugin-specs-nil-func", resp.ReqID)
	assert.Equal(t, "save plugin specs function is not initialized", response.Error)
}

// Test handling getPluginSpecs request
func TestHandleGetPluginSpecsRequest(t *testing.T) {
	session, registry, _, _, reader, writer := setupTestSessionWithoutFaultInjector()

	// Create mock custom plugin component
	comp := new(mockComponent)
	spec := pkgcustomplugins.Spec{
		PluginName:        "test-plugin",
		PluginType:        pkgcustomplugins.SpecTypeComponent,
		HealthStatePlugin: &pkgcustomplugins.Plugin{},
	}

	// Mock the component to implement CustomPluginRegisteree
	mockCustomPlugin := &struct {
		*mockComponent
		spec pkgcustomplugins.Spec
	}{
		mockComponent: comp,
		spec:          spec,
	}

	// We need to create a proper mock that implements both Component and CustomPluginRegisteree
	allComponents := []components.Component{mockCustomPlugin.mockComponent}
	registry.On("All").Return(allComponents)

	// Start the session in a separate goroutine
	go session.serve()
	defer close(reader)

	req := Request{
		Method: "getPluginSpecs",
	}

	reqData, _ := json.Marshal(req)

	// Send the request
	reader <- Body{
		Data:  reqData,
		ReqID: "test-get-plugin-specs",
	}

	// Read the response
	var resp Body
	select {
	case resp = <-writer:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for response")
	}

	// Parse the response
	var response Response
	err := json.Unmarshal(resp.Data, &response)
	require.NoError(t, err)

	// Check the response
	assert.Equal(t, "test-get-plugin-specs", resp.ReqID)
	assert.Empty(t, response.Error)
	// Since our mock doesn't properly implement CustomPluginRegisteree, we expect nil specs
	assert.Nil(t, response.CustomPluginSpecs)

	registry.AssertExpectations(t)
}

type testPluginRegisteree struct {
	*mockComponent
	custom bool
	spec   pkgcustomplugins.Spec
}

func (c *testPluginRegisteree) IsCustomPlugin() bool        { return c.custom }
func (c *testPluginRegisteree) Spec() pkgcustomplugins.Spec { return c.spec }

func TestProcessGetPluginSpecs_CustomPlugins(t *testing.T) {
	first := pkgcustomplugins.Spec{PluginName: "first", PluginType: pkgcustomplugins.SpecTypeComponent, HealthStatePlugin: &pkgcustomplugins.Plugin{}}
	second := pkgcustomplugins.Spec{PluginName: "second", PluginType: pkgcustomplugins.SpecTypeComponent, HealthStatePlugin: &pkgcustomplugins.Plugin{}}
	registry := new(mockComponentRegistry)
	registry.On("All").Return([]components.Component{
		new(mockComponent),
		&testPluginRegisteree{mockComponent: new(mockComponent), custom: false, spec: pkgcustomplugins.Spec{PluginName: "excluded", PluginType: pkgcustomplugins.SpecTypeComponent, HealthStatePlugin: &pkgcustomplugins.Plugin{}}},
		&testPluginRegisteree{mockComponent: new(mockComponent), custom: true, spec: first},
		&testPluginRegisteree{mockComponent: new(mockComponent), custom: true, spec: second},
	}).Once()

	s := &Session{componentsRegistry: registry}
	resp := &Response{}
	s.processGetPluginSpecs(resp)

	assert.Equal(t, pkgcustomplugins.Specs{first, second}, resp.CustomPluginSpecs)
	assert.Empty(t, resp.Error)
	registry.AssertExpectations(t)
}

func TestRejectInvalidPluginProfilesBeforeSaving(t *testing.T) {
	valid := func(name string) pkgcustomplugins.Spec {
		return pkgcustomplugins.Spec{PluginName: name, PluginType: pkgcustomplugins.SpecTypeComponent, RunMode: string(apiv1.RunModeTypeManual), HealthStatePlugin: &pkgcustomplugins.Plugin{}}
	}
	short := valid("short")
	short.Interval.Duration = 30 * time.Second
	expanded := valid("list")
	expanded.PluginType = pkgcustomplugins.SpecTypeComponentList
	expanded.ComponentList = []string{"collision", "collision"}
	for _, tc := range []struct {
		name      string
		specs     pkgcustomplugins.Specs
		errorText string
	}{
		{"short interval", pkgcustomplugins.Specs{short}, "interval is too short"},
		{"missing health plugin", pkgcustomplugins.Specs{{PluginName: "missing", PluginType: pkgcustomplugins.SpecTypeComponent}}, "state plugin is required"},
		{"duplicate names", pkgcustomplugins.Specs{valid("same"), valid("same")}, "duplicate component name"},
		{"expanded duplicates", pkgcustomplugins.Specs{expanded}, "duplicate component name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plugins.yaml")
			original := pkgcustomplugins.Specs{valid("existing")}
			_, err := pkgcustomplugins.SaveSpecs(path, original)
			require.NoError(t, err)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			saves := 0
			s := &Session{savePluginSpecsFunc: func(_ context.Context, specs pkgcustomplugins.Specs) (bool, error) {
				saves++
				return pkgcustomplugins.SaveSpecs(path, specs)
			}}
			resp := &Response{}
			require.Nil(t, s.processSetPluginSpecs(context.Background(), resp, tc.specs))
			require.Contains(t, resp.Error, tc.errorText)
			require.Zero(t, saves)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
			corrected := pkgcustomplugins.Specs{valid("corrected")}
			resp = &Response{}
			require.NotNil(t, s.processSetPluginSpecs(context.Background(), resp, corrected))
			require.Empty(t, resp.Error)
			loaded, err := pkgcustomplugins.LoadSpecs(path)
			require.NoError(t, err)
			require.Equal(t, "corrected", loaded[0].PluginName)
			resp = &Response{}
			require.Nil(t, s.processSetPluginSpecs(context.Background(), resp, corrected))
			require.Empty(t, resp.Error)
		})
	}
}
