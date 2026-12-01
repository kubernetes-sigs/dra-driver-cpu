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

package pod

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"k8s.io/client-go/kubernetes"
)

// GetHTTP requires HTTP 200 from a specific pod without routing to its IP from the test runner.
func GetHTTP(ctx context.Context, cs kubernetes.Interface, namespace, name string, port int, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var status int
	body, err := cs.CoreV1().RESTClient().Get().
		Namespace(namespace).Resource("pods").
		Name(fmt.Sprintf("http:%s:%d", name, port)).
		SubResource("proxy").Suffix(path).
		Do(ctx).StatusCode(&status).Raw()
	if err != nil {
		return "", fmt.Errorf("GET %s on pod %s/%s:%d through API proxy: %w", path, namespace, name, port, err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("GET %s on pod %s/%s:%d through API proxy: expected HTTP 200, got %d; body: %s", path, namespace, name, port, status, body)
	}
	return string(body), nil
}
