/*
Copyright 2025 The Kubernetes Authors.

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

package portforward_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/portforward"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientportforward "k8s.io/client-go/tools/portforward"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

func TestWithHTTP(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cancelBeforeStart bool
		rejectUpgrade     bool
		wantError         string
	}{
		{name: "callback owns a ready listener"},
		{name: "canceled before startup", cancelBeforeStart: true, wantError: "context canceled"},
		{name: "upgrade rejected", rejectUpgrade: true, wantError: "upgrade denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.rejectUpgrade {
					http.Error(w, "upgrade denied", http.StatusForbidden)
					return
				}
				if _, err := httpstream.Handshake(r, w, []string{clientportforward.PortForwardProtocolV1Name}); err != nil {
					t.Errorf("negotiate port-forward: %v", err)
					return
				}
				spdy.NewResponseUpgrader().UpgradeResponse(w, r, httpstream.NoOpNewStreamHandler)
			}))
			defer server.Close()
			config := &rest.Config{Host: server.URL}
			client, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.cancelBeforeStart {
				cancel()
			}
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "driver"}}
			var addr string
			err = portforward.WithHTTP(ctx, client, config, pod, 8080, io.Discard, func(baseURL string) {
				addr = strings.TrimPrefix(baseURL, "http://")
				conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
				if err != nil {
					t.Fatalf("connect to ready listener: %v", err)
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || addr != "" {
					t.Fatalf("got endpoint %q and error %v, want no callback and error containing %q", addr, err, tc.wantError)
				}
				if tc.cancelBeforeStart && !errors.Is(err, context.Canceled) {
					t.Errorf("expected wrapped context.Canceled, got %v", err)
				}
				return
			}
			if err != nil || addr == "" {
				t.Fatalf("got endpoint %q and error %v, want a ready listener", addr, err)
			}
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err == nil {
				t.Fatalf("listener stayed open after callback (close error: %v)", conn.Close())
			}
		})
	}
}
