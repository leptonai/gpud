// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/gin-gonic/gin"
	"github.com/swaggo/swag"
)

func TestSwaggerRegistration(t *testing.T) {
	doc, err := swag.ReadDoc()
	if err != nil {
		t.Fatalf("read registered Swagger document: %v", err)
	}

	var spec struct {
		Swagger string `json:"swagger"`
		Info    struct {
			Title string `json:"title"`
		} `json:"info"`
		Paths map[string]struct {
			Get struct {
				OperationID string `json:"operationId"`
			} `json:"get"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(doc), &spec); err != nil {
		t.Fatalf("decode Swagger document: %v", err)
	}
	if spec.Swagger != "2.0" {
		t.Errorf("swagger = %q, want %q", spec.Swagger, "2.0")
	}
	if spec.Info.Title != "GPUd API" {
		t.Errorf("info.title = %q, want %q", spec.Info.Title, "GPUd API")
	}
	if got := spec.Paths["/healthz"].Get.OperationID; got != "healthz" {
		t.Errorf("healthz GET operationId = %q, want %q", got, "healthz")
	}
}

func TestMainStaticRoutes(t *testing.T) {
	root := t.TempDir()
	apiDir := filepath.Join(root, "docs", "apis")
	if err := os.MkdirAll(apiDir, 0755); err != nil {
		t.Fatal(err)
	}
	const swaggerBody = `{"openapi":"3.0.0"}`
	const indexBody = "<html>swagger documentation</html>"
	for name, body := range map[string]string{"swagger.json": swaggerBody, "index.html": indexBody} {
		if err := os.WriteFile(filepath.Join(apiDir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(workingDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	mockey.PatchConvey("register static routes and run", t, func() {
		var router *gin.Engine
		var addresses []string
		sentinel := errors.New("listener sentinel error")
		mockey.Mock((*gin.Engine).Run).To(func(engine *gin.Engine, addr ...string) error {
			router = engine
			addresses = append([]string(nil), addr...)
			return sentinel
		}).Build()

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			main()
		}()
		if got := strings.TrimSpace(fmt.Sprint(recovered)); got != sentinel.Error() {
			t.Fatalf("panic = %q, want %q", got, sentinel.Error())
		}
		if !reflect.DeepEqual(addresses, []string{":80"}) {
			t.Fatalf("Run addresses = %v, want [:80]", addresses)
		}
		if router == nil {
			t.Fatal("Run did not receive a router")
		}
		for _, tc := range []struct {
			name string
			path string
			body string
		}{
			{"openapi", "/static/api/v1/openapi.yaml", swaggerBody},
			{"docs", "/api/v1/docs", indexBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
				if response.Code != http.StatusOK {
					t.Errorf("status = %d, want %d", response.Code, http.StatusOK)
				}
				if got := response.Body.String(); got != tc.body {
					t.Errorf("body = %q, want %q", got, tc.body)
				}
			})
		}
	})
}
