/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
)

// TestRunUsesConfigSysFSOverlay: run() must build the sysfs overlay from cfg, not the pre-merge driverFlags.
func TestRunUsesConfigSysFSOverlay(t *testing.T) {
	cfg := driverconfig.Default()
	cfg.CheckpointDir = t.TempDir()
	cfg.SysFSOverlay = filepath.Join(t.TempDir(), "does-not-exist.yaml")

	err := run(testr.New(t), cfg)
	if err == nil {
		t.Fatal("run() succeeded, want error reading missing sysfs overlay")
	}
	if !strings.Contains(err.Error(), "read sysfs overlay") {
		t.Fatalf("run() error = %v, want sysfs overlay read error (cfg.SysFSOverlay was ignored)", err)
	}
}

// TestRunFailsOnHTTPBindError: run() must report a bind failure before driver setup.
func TestRunFailsOnHTTPBindError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	cfg := driverconfig.Default()
	cfg.CheckpointDir = t.TempDir()
	cfg.BindAddress = listener.Addr().String()

	err = run(testr.New(t), cfg)
	if err == nil {
		t.Fatal("run() succeeded, want HTTP bind error")
	}
	if want := "failed to bind HTTP server to " + cfg.BindAddress; !strings.Contains(err.Error(), want) {
		t.Fatalf("run() error = %v, want error containing %q", err, want)
	}
}

func TestReadiness(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name  string
		setup func(r *readiness)
		want  bool
	}{
		{
			name:  "before start",
			setup: func(r *readiness) {},
			want:  false,
		},
		{
			name: "started with nil sync checker",
			setup: func(r *readiness) {
				r.setStarted(t.Context(), nil)
			},
			want: false,
		},
		{
			name: "started before initial synchronize",
			setup: func(r *readiness) {
				r.setStarted(t.Context(), func() bool { return false })
			},
			want: false,
		},
		{
			name: "started and synchronized",
			setup: func(r *readiness) {
				r.setStarted(t.Context(), func() bool { return true })
			},
			want: true,
		},
		{
			name: "context canceled after synchronize",
			setup: func(r *readiness) {
				r.setStarted(canceledCtx, func() bool { return true })
			},
			want: false,
		},
		{
			name: "stopping after synchronize",
			setup: func(r *readiness) {
				r.setStarted(t.Context(), func() bool { return true })
				r.setStopping()
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r readiness
			tc.setup(&r)
			if got := r.ready(); got != tc.want {
				t.Fatalf("ready() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewHTTPMux(t *testing.T) {
	tests := []struct {
		name       string
		ready      bool
		path       string
		wantStatus int
	}{
		{name: "livez while not ready", ready: false, path: "/livez", wantStatus: http.StatusOK},
		{name: "livez while ready", ready: true, path: "/livez", wantStatus: http.StatusOK},
		{name: "readyz while not ready", ready: false, path: "/readyz", wantStatus: http.StatusServiceUnavailable},
		{name: "readyz while ready", ready: true, path: "/readyz", wantStatus: http.StatusOK},
		{name: "healthz alias while not ready", ready: false, path: "/healthz", wantStatus: http.StatusServiceUnavailable},
		{name: "healthz alias while ready", ready: true, path: "/healthz", wantStatus: http.StatusOK},
		{name: "metrics while not ready", ready: false, path: "/metrics", wantStatus: http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mux := newHTTPMux(func() bool { return tc.ready })
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("GET %s status = %d, want %d", tc.path, rec.Code, tc.wantStatus)
			}
		})
	}
}
