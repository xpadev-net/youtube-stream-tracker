package k8s

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/xpadev-net/youtube-stream-tracker/internal/monitortoken"
)

func TestPodNamePrefix(t *testing.T) {
	if PodNamePrefix != "stream-monitor-" {
		t.Errorf("PodNamePrefix = %v, want stream-monitor-", PodNamePrefix)
	}
}

func TestLabelConstants(t *testing.T) {
	if LabelApp != "app" {
		t.Errorf("LabelApp = %v, want app", LabelApp)
	}

	if LabelAppValue != "stream-monitor" {
		t.Errorf("LabelAppValue = %v, want stream-monitor", LabelAppValue)
	}

	if LabelMonitorID != "monitor-id" {
		t.Errorf("LabelMonitorID = %v, want monitor-id", LabelMonitorID)
	}
}

func TestPodNameFormat(t *testing.T) {
	monitorID := "mon-0190a5c8-e4b0-7d8a-9c1d-2e3f4a5b6c7d"
	expectedPodName := PodNamePrefix + monitorID

	if expectedPodName != "stream-monitor-mon-0190a5c8-e4b0-7d8a-9c1d-2e3f4a5b6c7d" {
		t.Errorf("Pod name format = %v, want stream-monitor-mon-0190a5c8-e4b0-7d8a-9c1d-2e3f4a5b6c7d", expectedPodName)
	}
}

// TestCreatePodParams tests the structure of CreatePodParams
func TestCreatePodParams(t *testing.T) {
	params := CreatePodParams{
		MonitorID:         "mon-123",
		StreamURL:         "https://www.youtube.com/watch?v=test",
		CallbackURL:       "http://gateway:8080",
		InternalAPIKey:    "internal-key",
		WebhookURL:        "https://example.com/webhook",
		WebhookSigningKey: "signing-key",
		HTTPProxy:         "",
		HTTPSProxy:        "",
		OwnerUID:          "owner-uid",
		OwnerName:         "mon-123",
	}

	if params.MonitorID != "mon-123" {
		t.Errorf("CreatePodParams.MonitorID = %v, want mon-123", params.MonitorID)
	}

	if params.StreamURL != "https://www.youtube.com/watch?v=test" {
		t.Errorf("CreatePodParams.StreamURL = %v, want https://www.youtube.com/watch?v=test", params.StreamURL)
	}

	if params.OwnerName != "mon-123" {
		t.Errorf("CreatePodParams.OwnerName = %v, want mon-123", params.OwnerName)
	}
}

// TestConfigStructure tests the Config structure
func TestConfigStructure(t *testing.T) {
	cfg := Config{
		InCluster:      false,
		KubeConfigPath: "/path/to/kubeconfig",
		Namespace:      "default",
		WorkerImage:    "stream-monitor-worker",
		WorkerImageTag: "latest",
	}

	if cfg.Namespace != "default" {
		t.Errorf("Config.Namespace = %v, want default", cfg.Namespace)
	}

	if cfg.WorkerImage != "stream-monitor-worker" {
		t.Errorf("Config.WorkerImage = %v, want stream-monitor-worker", cfg.WorkerImage)
	}
}

// TestCreateWorkerPodRejectsEmptyOwnerUID verifies that CreateWorkerPod
// fails fast with a clear error when OwnerUID is empty, instead of letting
// the Kubernetes API server reject the Pod create with a less obvious
// validation error (the API server requires ownerReferences[].uid to be
// non-empty). The zero-value Client (nil clientset) is safe to use here
// because the empty-OwnerUID check happens before any use of c.clientset.
func TestCreateWorkerPodRejectsEmptyOwnerUID(t *testing.T) {
	c := &Client{namespace: "default"}
	_, err := c.CreateWorkerPod(context.Background(), CreatePodParams{
		MonitorID: "mon-123",
		OwnerName: "mon-123",
		OwnerUID:  "",
	})
	if err == nil {
		t.Fatal("CreateWorkerPod() with empty OwnerUID = nil error, want an error")
	}
}

// Note: Full integration tests for Kubernetes client would require:
// - A test Kubernetes cluster (e.g., kind)
// - Mock Kubernetes API server
// - Test fixtures for Pod creation/deletion
// These are beyond the scope of basic unit tests and should be part of
// integration test suite with proper test infrastructure.

// TestCreateWorkerPodHardening verifies the Pod-level security posture of worker Pods.
func TestCreateWorkerPodHardening(t *testing.T) {
	c := &Client{
		clientset:   fake.NewSimpleClientset(),
		namespace:   "default",
		workerImage: "stream-monitor-worker",
		workerTag:   "latest",
	}
	pod, err := c.CreateWorkerPod(context.Background(), CreatePodParams{
		MonitorID: "mon-123",
		OwnerName: "mon-123",
		OwnerUID:  "uid-1",
	})
	if err != nil {
		t.Fatalf("CreateWorkerPod() error = %v", err)
	}
	if a := pod.Spec.AutomountServiceAccountToken; a == nil || *a {
		t.Errorf("AutomountServiceAccountToken = %v, want false", a)
	}
	sc := pod.Spec.SecurityContext
	if sc == nil || sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod seccompProfile = %+v, want RuntimeDefault", sc)
	}
	res := pod.Spec.Containers[0].Resources
	if _, ok := res.Limits[corev1.ResourceEphemeralStorage]; !ok {
		t.Error("ephemeral-storage limit is not set")
	}
	if _, ok := res.Requests[corev1.ResourceEphemeralStorage]; !ok {
		t.Error("ephemeral-storage request is not set")
	}
}

// TestCreateWorkerPodUsesPerMonitorToken verifies workers never receive the
// master internal key, only a token derived for their own monitor.
func TestCreateWorkerPodUsesPerMonitorToken(t *testing.T) {
	for _, secretsName := range []string{"", "stream-monitor-secrets"} {
		c := &Client{clientset: fake.NewSimpleClientset(), namespace: "default", workerImage: "w", workerTag: "latest"}
		pod, err := c.CreateWorkerPod(context.Background(), CreatePodParams{
			MonitorID:      "mon-123",
			OwnerName:      "mon-123",
			OwnerUID:       "uid-1",
			InternalAPIKey: "master-key",
			SecretsName:    secretsName,
		})
		if err != nil {
			t.Fatalf("CreateWorkerPod() error = %v", err)
		}
		var found bool
		for _, e := range pod.Spec.Containers[0].Env {
			if e.Name == "INTERNAL_API_KEY" {
				found = true
				if e.Value == "master-key" || e.ValueFrom != nil || !monitortoken.Verify("master-key", "mon-123", e.Value) {
					t.Errorf("secrets=%q: INTERNAL_API_KEY = %+v, want derived token", secretsName, e)
				}
			}
		}
		if !found {
			t.Errorf("secrets=%q: INTERNAL_API_KEY env missing", secretsName)
		}
	}
}

func TestCreateWorkerPodLegacyWorkerKey(t *testing.T) {
	c := &Client{clientset: fake.NewSimpleClientset(), namespace: "default", workerImage: "w", workerTag: "latest", legacyWorkerKey: true}
	pod, err := c.CreateWorkerPod(context.Background(), CreatePodParams{
		MonitorID: "mon-123", OwnerName: "mon-123", OwnerUID: "uid-1", InternalAPIKey: "master-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == "INTERNAL_API_KEY" && e.Value != "master-key" {
			t.Errorf("legacy mode INTERNAL_API_KEY = %q, want master key", e.Value)
		}
	}
}

func envMap(pod *corev1.Pod) map[string]string {
	m := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		m[e.Name] = e.Value
	}
	return m
}

func TestCreateWorkerPodProxyEnv(t *testing.T) {
	c := &Client{
		clientset:        fake.NewSimpleClientset(),
		namespace:        "default",
		workerImage:      "w",
		workerTag:        "latest",
		workerHTTPProxy:  "http://proxy:3128",
		workerHTTPSProxy: "http://proxy:3129",
	}
	pod, err := c.CreateWorkerPod(context.Background(), CreatePodParams{MonitorID: "mon-1", OwnerName: "mon-1", OwnerUID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(pod)
	if env["HTTP_PROXY"] != "http://proxy:3128" || env["HTTPS_PROXY"] != "http://proxy:3129" {
		t.Errorf("proxy env = %v/%v", env["HTTP_PROXY"], env["HTTPS_PROXY"])
	}

	// No proxy configured: nothing is injected.
	c2 := &Client{clientset: fake.NewSimpleClientset(), namespace: "default", workerImage: "w", workerTag: "latest"}
	pod2, err := c2.CreateWorkerPod(context.Background(), CreatePodParams{MonitorID: "mon-2", OwnerName: "mon-2", OwnerUID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	env2 := envMap(pod2)
	if _, ok := env2["HTTP_PROXY"]; ok {
		t.Error("HTTP_PROXY must not be set without configuration")
	}
}

func TestCreateWorkerPodManifestMaxBytesEnv(t *testing.T) {
	c := &Client{clientset: fake.NewSimpleClientset(), namespace: "default", workerImage: "w", workerTag: "latest", workerManifestMaxBytes: 33554432}
	pod, err := c.CreateWorkerPod(context.Background(), CreatePodParams{MonitorID: "mon-1", OwnerName: "mon-1", OwnerUID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if got := envMap(pod)["MANIFEST_MAX_BYTES"]; got != "33554432" {
		t.Errorf("MANIFEST_MAX_BYTES = %q", got)
	}
	c2 := &Client{clientset: fake.NewSimpleClientset(), namespace: "default", workerImage: "w", workerTag: "latest"}
	pod2, err := c2.CreateWorkerPod(context.Background(), CreatePodParams{MonitorID: "mon-2", OwnerName: "mon-2", OwnerUID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := envMap(pod2)["MANIFEST_MAX_BYTES"]; ok {
		t.Error("MANIFEST_MAX_BYTES must not be set without configuration")
	}
}
