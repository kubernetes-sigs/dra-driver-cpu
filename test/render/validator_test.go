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

// Package render judges one already-rendered DaemonSet: the kubelet root has to
// reach both mount paths and the driver flag as the same directory, or the driver
// registers where the kubelet is not watching, which is issue #231. The node
// name the driver registers under has to come from the Node object, not the
// kernel hostname, or ResourceSlice publishing fails to find the node owner.
// The checkpoint directory has to reach both the container mount and the
// hostPath volume, or the durable ledger is recreated with every pod.
// When -configmap is given, it also verifies the driver config flag, volume
// binding, and that config.yaml decodes and validates as v1alpha1.
// Rendering and the expected values come from hack/ci/helm-render-check.sh.
package render

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"testing"

	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	driverContainer          = "dracpu"
	pluginsVolume            = "device-plugin"
	registryVolume           = "plugin-registry"
	checkpointVolume         = "checkpoint-dir"
	defaultCheckpoint        = "/run/dra-driver-cpu"
	rootFlag                 = "--kubelet-root-dir"
	rootFlagShort            = "-kubelet-root-dir"
	nodeNameEnv              = "NODE_NAME"
	nodeNameFieldPath        = "spec.nodeName"
	overrideFlag             = "--hostname-override"
	overrideFlagShort        = "-hostname-override"
	exposePCIeRootsFlag      = "--expose-pcie-roots"
	exposePCIeRootsFlagShort = "-expose-pcie-roots"
	configFlagLong           = "--config"
	configFlagShort          = "-config"
	configFlag               = "--config=/etc/dracpu/config.yaml"
	configVolume             = "driver-config"
	configMountPath          = "/etc/dracpu"
)

var (
	manifest           = flag.String("manifest", "", "path to a rendered DaemonSet")
	configMapManifest  = flag.String("configmap", "", "path to a rendered driver config ConfigMap")
	expectedRoot       = flag.String("expected-root", "", "the kubelet root the mounts and the flag must derive from")
	expectedCheckpoint = flag.String("expected-checkpoint-dir", defaultCheckpoint, "the checkpoint directory the mount and hostPath must use")
	expectFlag         = flag.Bool("expect-root-flag", false, "whether the chart should pass "+rootFlag)
	checkOverride      = flag.Bool("check-hostname-override", false, "whether to judge how the node name reaches the driver")
)

// validated says the checks below ran to the end. `go test -run` exits 0 when
// its pattern matches nothing, and a test that skips exits 0 too, so a renamed,
// deleted or short-circuited test would otherwise leave every caller green with
// nothing asserted.
var validated bool

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 && (*manifest != "" || *configMapManifest != "") && !validated {
		fmt.Fprintf(os.Stderr, "no test validated the given manifests (manifest=%q configmap=%q)\n", *manifest, *configMapManifest)
		code = 1
	}
	os.Exit(code)
}

func TestRenderedDaemonSet(t *testing.T) {
	if *manifest == "" {
		t.Skip("no -manifest given; run this through `make helm-render-check`")
	}
	ds, err := readSingleObject[appsv1.DaemonSet](*manifest, appsv1.SchemeGroupVersion.String(), "DaemonSet")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRoot(ds, *expectedRoot, *expectFlag); err != nil {
		t.Fatal(err)
	}
	c, err := driver(ds)
	if err != nil {
		t.Fatal(err)
	}
	for name, probe := range map[string]*corev1.Probe{
		"liveness":  c.LivenessProbe,
		"readiness": c.ReadinessProbe,
	} {
		if probe == nil || probe.HTTPGet == nil {
			t.Fatalf("%s probe must use HTTP", name)
		}
		if probe.HTTPGet.Path != "/healthz" {
			t.Fatalf("%s probe path = %q, want /healthz", name, probe.HTTPGet.Path)
		}
	}
	if err := checkCheckpoint(ds, *expectedCheckpoint); err != nil {
		t.Fatal(err)
	}
	if err := checkNoFlag(c, exposePCIeRootsFlag, exposePCIeRootsFlagShort); err != nil {
		t.Fatal(err)
	}
	if *checkOverride {
		if err := checkNodeName(ds); err != nil {
			t.Fatal(err)
		}
	}
	if *configMapManifest != "" {
		if err := checkConfigMap(ds, c, *configMapManifest); err != nil {
			t.Fatal(err)
		}
	}
	validated = true
}

// readSingleObject takes the one object matching apiVersion and kind out of a
// rendered stream. Nothing stops a template file holding more than one
// document, and reading only the first would leave a second one unjudged.
//
// Documents are judged before they are given a type. Decoding straight into a
// typed struct drops fields that type does not have, so a document of
// unrelated keys would arrive empty and read as a comment.
func readSingleObject[T any](p, apiVersion, kind string) (*T, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var found []*T
	r := utilyaml.NewYAMLReader(bufio.NewReader(f))
	for i := 0; ; i++ {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s document %d: %w", p, i, err)
		}
		if commentOnly(doc) {
			continue
		}
		raw, err := utilyaml.ToJSON(doc)
		if err != nil {
			return nil, fmt.Errorf("%s document %d: %w", p, i, err)
		}
		var tm metav1.TypeMeta
		if err := json.Unmarshal(raw, &tm); err != nil {
			return nil, fmt.Errorf("%s document %d: %w", p, i, err)
		}
		if tm.APIVersion != apiVersion || tm.Kind != kind {
			return nil, fmt.Errorf("%s document %d: want %s %s, got apiVersion %q and kind %q",
				p, i, apiVersion, kind, tm.APIVersion, tm.Kind)
		}
		obj := new(T)
		if err := json.Unmarshal(raw, obj); err != nil {
			return nil, fmt.Errorf("%s document %d: %w", p, i, err)
		}
		found = append(found, obj)
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("%s holds %d %ss, want one", p, len(found), kind)
	}
	return found[0], nil
}

// commentOnly reports whether the document holds nothing but comments. The
// template's own licence header renders as one. An explicit null or {} is not
// one: Helm keeps both, so they have to face the check below.
func commentOnly(doc []byte) bool {
	for line := range bytes.SplitSeq(doc, []byte("\n")) {
		if t := bytes.TrimSpace(line); len(t) > 0 && !bytes.HasPrefix(t, []byte("#")) {
			return false
		}
	}
	return true
}

func checkRoot(ds *appsv1.DaemonSet, root string, wantFlag bool) error {
	c, err := driver(ds)
	if err != nil {
		return err
	}
	errs := []error{
		checkBinding(ds, c, pluginsVolume, path.Join(root, "plugins"), corev1.HostPathDirectory),
		checkBinding(ds, c, registryVolume, path.Join(root, "plugins_registry"), corev1.HostPathDirectory),
		checkFlag(c, root, wantFlag),
	}
	return errors.Join(errs...)
}

// checkCheckpoint judges the durable-ledger path as one binding, then pins the
// hostPath type: the standard directory does not have to exist before the first
// driver pod starts on a node.
func checkCheckpoint(ds *appsv1.DaemonSet, want string) error {
	c, err := driver(ds)
	if err != nil {
		return err
	}
	return checkBinding(ds, c, checkpointVolume, want, corev1.HostPathDirectoryOrCreate)
}

func driver(ds *appsv1.DaemonSet) (*corev1.Container, error) {
	var found []*corev1.Container
	for i := range ds.Spec.Template.Spec.Containers {
		if c := &ds.Spec.Template.Spec.Containers[i]; c.Name == driverContainer {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("%d containers named %q, want one", len(found), driverContainer)
	}
	return found[0], nil
}

// checkBinding reads the mount and its volume as one: the driver writes through
// the mount and the kubelet reads the host path behind it.
func checkBinding(ds *appsv1.DaemonSet, c *corev1.Container, name, want string, wantType corev1.HostPathType) error {
	var mounts []corev1.VolumeMount
	for _, m := range c.VolumeMounts {
		if m.Name == name {
			mounts = append(mounts, m)
		}
	}
	if len(mounts) != 1 {
		return fmt.Errorf("%d mounts named %q, want one", len(mounts), name)
	}
	m := mounts[0]
	var errs []error
	if m.MountPath != want {
		errs = append(errs, fmt.Errorf("mount %q is at %q, want %q", name, m.MountPath, want))
	}
	// The sockets are created here, so a partial view of the directory leaves the
	// kubelet watching a different one.
	if m.ReadOnly {
		errs = append(errs, fmt.Errorf("mount %q is read-only", name))
	}
	if m.SubPath != "" || m.SubPathExpr != "" {
		errs = append(errs, fmt.Errorf("mount %q carries a subPath", name))
	}

	var volumes []corev1.Volume
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.Name == name {
			volumes = append(volumes, v)
		}
	}
	if len(volumes) != 1 {
		return errors.Join(append(errs, fmt.Errorf("%d volumes named %q, want one", len(volumes), name))...)
	}
	host := volumes[0].HostPath
	if host == nil {
		return errors.Join(append(errs, fmt.Errorf("volume %q is not a hostPath", name))...)
	}
	if host.Path != want {
		errs = append(errs, fmt.Errorf("volume %q points at %q, want %q", name, host.Path, want))
	}
	// The kubelet creates both directories under its root at startup, so a
	// missing one means the root is wrong. Directory refuses to start the pod
	// there, where an unset type would mount an empty directory instead. The
	// checkpoint directory, unlike the kubelet directories, is driver-owned
	// and may need to be created on first use.
	if host.Type == nil || *host.Type != wantType {
		errs = append(errs, fmt.Errorf("volume %q has hostPath type %s, want %q", name, typeOf(host), wantType))
	}
	return errors.Join(errs...)
}

func typeOf(host *corev1.HostPathVolumeSource) string {
	if host.Type == nil {
		return "unset"
	}
	return fmt.Sprintf("%q", *host.Type)
}

// checkFlag looks for the argument the chart manages. At the default the chart
// says nothing, leaving the root to the driver's own.
func checkFlag(c *corev1.Container, root string, want bool) error {
	var found []string
	for _, arg := range append(append([]string{}, c.Command...), c.Args...) {
		// The driver parses with the flag package, which takes one dash or two
		// and rejects more, so only those two spellings name the root. Which of
		// them the chart used is judged below.
		if name, _, _ := strings.Cut(arg, "="); name == rootFlag || name == rootFlagShort {
			found = append(found, arg)
		}
	}
	if !want {
		if len(found) != 0 {
			return fmt.Errorf("the chart passes %v at the default root, want none", found)
		}
		return nil
	}
	if len(found) != 1 {
		return fmt.Errorf("%d %s arguments, want one", len(found), rootFlag)
	}
	if got := found[0]; got != rootFlag+"="+root {
		return fmt.Errorf("the chart passes %q, want %q", got, rootFlag+"="+root)
	}
	return nil
}

// checkNodeName judges how the chart pins the node the driver registers under.
// The kernel hostname may differ from the Node object name (e.g. it is an IP
// address), which breaks ResourceSlice publishing, so the chart has to supply
// the Node name through the NODE_NAME downward API env var. The removed
// --hostname-override flag must not be passed.
func checkNodeName(ds *appsv1.DaemonSet) error {
	c, err := driver(ds)
	if err != nil {
		return err
	}
	if err := checkNoFlag(c, overrideFlag, overrideFlagShort); err != nil {
		return err
	}
	return checkNodeNameEnv(c)
}

// checkNodeNameEnv pins the downward API source of the node name: a missing or
// renamed env leaves the driver registering under the kernel hostname.
func checkNodeNameEnv(c *corev1.Container) error {
	var found []corev1.EnvVar
	for _, e := range c.Env {
		if e.Name == nodeNameEnv {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		return fmt.Errorf("%d env vars named %q, want one", len(found), nodeNameEnv)
	}
	e := found[0]
	if e.ValueFrom == nil || e.ValueFrom.FieldRef == nil {
		return fmt.Errorf("env %q is not a fieldRef", nodeNameEnv)
	}
	if want := nodeNameFieldPath; e.ValueFrom.FieldRef.FieldPath != want {
		return fmt.Errorf("env %q comes from %q, want %q", nodeNameEnv, e.ValueFrom.FieldRef.FieldPath, want)
	}
	return nil
}

func checkNoFlag(c *corev1.Container, long, short string) error {
	for _, arg := range append(append([]string{}, c.Command...), c.Args...) {
		if name, _, _ := strings.Cut(arg, "="); name == long || name == short {
			return fmt.Errorf("the chart passes %q, but the flag was removed", arg)
		}
	}
	return nil
}

func checkConfigMap(ds *appsv1.DaemonSet, c *corev1.Container, filePath string) error {
	allArgs := append(append([]string{}, c.Command...), c.Args...)
	var configArgs []string
	for _, arg := range allArgs {
		if name, _, _ := strings.Cut(arg, "="); name == configFlagLong || name == configFlagShort {
			configArgs = append(configArgs, arg)
		}
	}
	if len(configArgs) != 1 || configArgs[0] != configFlag {
		return fmt.Errorf("driver container command/args %v: want single %q, got %v", allArgs, configFlag, configArgs)
	}

	cm, err := readSingleObject[corev1.ConfigMap](filePath, corev1.SchemeGroupVersion.String(), "ConfigMap")
	if err != nil {
		return err
	}

	var mounts []corev1.VolumeMount
	for _, m := range c.VolumeMounts {
		if m.Name == configVolume {
			mounts = append(mounts, m)
		}
	}
	if len(mounts) != 1 || mounts[0].MountPath != configMountPath || !mounts[0].ReadOnly {
		return fmt.Errorf("expected single read-only %q mount at %q, got %+v", configVolume, configMountPath, mounts)
	}

	var volumes []corev1.Volume
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.Name == configVolume {
			volumes = append(volumes, v)
		}
	}
	if len(volumes) != 1 || volumes[0].ConfigMap == nil || volumes[0].ConfigMap.Name != cm.Name {
		return fmt.Errorf("expected single %q ConfigMap volume referencing %q, got %+v", configVolume, cm.Name, volumes)
	}

	raw, ok := cm.Data["config.yaml"]
	if !ok {
		return fmt.Errorf("%s ConfigMap %q is missing data[config.yaml]", filePath, cm.Name)
	}
	cfg, err := driverconfigv1alpha1.Decode([]byte(raw))
	if err != nil {
		return fmt.Errorf("%s decode %s config.yaml: %w", filePath, driverconfigv1alpha1.APIVersion, err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("%s validate %s config.yaml: %w", filePath, driverconfigv1alpha1.APIVersion, err)
	}
	return nil
}
