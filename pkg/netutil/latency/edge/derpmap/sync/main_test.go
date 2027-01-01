// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bytedance/mockey"
	"tailscale.com/tailcfg"

	"github.com/leptonai/gpud/pkg/netutil/latency/edge/derpmap"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestMainMarshalError(t *testing.T) {
	const response = `{"Regions":{"1":{"RegionID":1,"RegionCode":"sea","RegionName":"Seattle"}}}`
	var requestedURL string
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestedURL = req.URL.String()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	root := t.TempDir()
	workingDir := filepath.Join(root, "sync")
	if err := os.Mkdir(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	originalDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workingDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	marshalErr := errors.New("marshal failed")
	var marshalValue any
	var marshalPrefix, marshalIndent string
	mockey.PatchConvey("report marshal error", t, func() {
		mockey.Mock(json.MarshalIndent).To(func(v any, prefix, indent string) ([]byte, error) {
			marshalValue, marshalPrefix, marshalIndent = v, prefix, indent
			return nil, marshalErr
		}).Build()
		originalStdout := os.Stdout
		func() {
			os.Stdout = writer
			defer func() { os.Stdout = originalStdout }()
			main()
		}()
	})
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if requestedURL != derpmap.TailscaleDERPMapURL {
		t.Errorf("requested URL = %q, want %q", requestedURL, derpmap.TailscaleDERPMapURL)
	}
	got, ok := marshalValue.(*tailcfg.DERPMap)
	if !ok || got == nil {
		t.Fatalf("marshal input = %#v, want non-nil *tailcfg.DERPMap", marshalValue)
	}
	region := got.Regions[1]
	if region == nil || region.RegionID != 1 || region.RegionName != "Seattle" || region.RegionCode != "sea" {
		t.Errorf("marshal region = %+v, want region 1 named Seattle with code sea", region)
	}
	if marshalPrefix != "" || marshalIndent != "  " {
		t.Errorf("marshal prefix, indent = %q, %q; want empty prefix and two spaces", marshalPrefix, marshalIndent)
	}
	if !strings.Contains(string(output), "failed to marshal DERP map:") || !strings.Contains(string(output), marshalErr.Error()) {
		t.Errorf("output does not report marshal error: %s", output)
	}
	data, err := os.ReadFile(filepath.Join(root, "derpmap.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Errorf("written data = %q, want empty file", data)
	}
}

func TestMainDownloadAndWriteErrors(t *testing.T) {
	downloadErr := errors.New("transport failed")
	var requestedURL string
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestedURL = req.URL.String()
		return nil, downloadErr
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	root := t.TempDir()
	workingDir := filepath.Join(root, "sync")
	if err := os.Mkdir(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "derpmap.json")
	if err := os.Mkdir(destination, 0o755); err != nil {
		t.Fatal(err)
	}
	originalDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workingDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	originalStdout := os.Stdout
	func() {
		os.Stdout = writer
		defer func() { os.Stdout = originalStdout }()
		main()
	}()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	if requestedURL != derpmap.TailscaleDERPMapURL {
		t.Errorf("requested URL = %q, want %q", requestedURL, derpmap.TailscaleDERPMapURL)
	}
	if !strings.Contains(string(output), "failed to get DERP map:") || !strings.Contains(string(output), downloadErr.Error()) {
		t.Errorf("output does not report download error: %s", output)
	}
	if !strings.Contains(string(output), "failed to write DERP map:") {
		t.Errorf("output does not report write error: %s", output)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Errorf("destination %q is not a directory", destination)
	}
}

func TestMainWritesDownloadedDERPMap(t *testing.T) {
	const response = `{"Regions":{"1":{"RegionID":1,"RegionCode":"sea","RegionName":"Seattle","Nodes":[{"Name":"1a","RegionID":1,"HostName":"derp.example.com"}]}}}`
	var requestedURL string
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestedURL = req.URL.String()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	root := t.TempDir()
	workingDir := filepath.Join(root, "sync")
	if err := os.Mkdir(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	originalDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workingDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	main()

	if requestedURL != derpmap.TailscaleDERPMapURL {
		t.Fatalf("requested URL = %q, want %q", requestedURL, derpmap.TailscaleDERPMapURL)
	}
	data, err := os.ReadFile(filepath.Join(root, "derpmap.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got tailcfg.DERPMap
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode written map: %v", err)
	}
	region := got.Regions[1]
	if region == nil || region.RegionID != 1 || region.RegionName != "Seattle" || region.RegionCode != "sea" {
		t.Fatalf("written region = %+v, want region 1 named Seattle with code sea", region)
	}
	var compact, indented bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		t.Fatal(err)
	}
	if err := json.Indent(&indented, compact.Bytes(), "", "  "); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, indented.Bytes()) || !bytes.Contains(data, []byte("\n  ")) {
		t.Errorf("written map is not two-space-indented JSON: %s", data)
	}
}
