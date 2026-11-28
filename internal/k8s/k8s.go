package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"

	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/apis/streamtracker/v1alpha1"
	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
	"github.com/xpadev-net/youtube-stream-tracker/internal/monitortoken"
	"go.uber.org/zap"
)

const (
	// LabelApp is the app label for worker pods.
	LabelApp = "app"
	// LabelAppValue is the value for the app label.
	LabelAppValue = "stream-monitor"
	// LabelMonitorID is the label key for monitor ID.
	LabelMonitorID = "monitor-id"
	// PodNamePrefix is the prefix for worker pod names.
	PodNamePrefix = "stream-monitor-"
)

// Client wraps Kubernetes client operations.
type Client struct {
	clientset   kubernetes.Interface
	namespace   string
	workerImage string
	workerTag   string

	// legacyWorkerKey makes new worker Pods receive the master internal key
	// instead of a per-monitor token (rolling-upgrade compatibility).
	legacyWorkerKey bool

	workerManifestMaxBytes int64
	workerHTTPProxy        string
	workerHTTPSProxy       string
}

// Config holds configuration for creating a K8s client.
type Config struct {
	InCluster      bool
	KubeConfigPath string
	Namespace      string
	WorkerImage    string
	WorkerImageTag string
	// LegacyWorkerKey: see Client.legacyWorkerKey.
	LegacyWorkerKey bool

	// WorkerHTTPProxy / WorkerHTTPSProxy are set as HTTP_PROXY / HTTPS_PROXY
	// on every worker Pod. They never affect this process's own traffic.
	WorkerHTTPProxy  string
	WorkerHTTPSProxy string
	// WorkerManifestMaxBytes, when > 0, is set as MANIFEST_MAX_BYTES on every worker Pod.
	WorkerManifestMaxBytes int64
}

// BuildRESTConfig builds the *rest.Config used to talk to the Kubernetes
// API server, either the in-cluster config (when running as a Pod) or a
// kubeconfig file (for local development). Both the typed *kubernetes.
// Clientset (used for Pod management, see NewClient) and the dynamic.
// Interface (used for StreamMonitor access, see internal/k8s/store) are
// built from this same config, so this is the single place that decides
// how to reach the cluster.
func BuildRESTConfig(cfg Config) (*rest.Config, error) {
	if cfg.InCluster {
		config, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("create in-cluster config: %w", err)
		}
		return config, nil
	}

	kubeconfig := cfg.KubeConfigPath
	if kubeconfig == "" {
		if home := homedir.HomeDir(); home != "" {
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("create out-of-cluster config: %w", err)
	}
	return config, nil
}

// NewClient creates a new Kubernetes client.
func NewClient(cfg Config) (*Client, error) {
	config, err := BuildRESTConfig(cfg)
	if err != nil {
		return nil, err
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create clientset: %w", err)
	}

	namespace := cfg.Namespace
	if namespace == "" {
		namespace = "default"
	}

	return &Client{
		clientset:   clientset,
		namespace:   namespace,
		workerImage: cfg.WorkerImage,
		workerTag:   cfg.WorkerImageTag,

		legacyWorkerKey: cfg.LegacyWorkerKey,

		workerHTTPProxy:  cfg.WorkerHTTPProxy,
		workerHTTPSProxy: cfg.WorkerHTTPSProxy,

		workerManifestMaxBytes: cfg.WorkerManifestMaxBytes,
	}, nil
}

// CreatePodParams contains parameters for creating a worker pod.
type CreatePodParams struct {
	MonitorID         string
	StreamURL         string
	CallbackURL       string
	InternalAPIKey    string
	WebhookURL        string
	WebhookSigningKey string
	Config            *model.MonitorConfig
	Metadata          json.RawMessage
	HTTPProxy         string
	HTTPSProxy        string
	SecretsName       string
	// InternalAPIKeyName is only used in legacy-worker-key mode.
	InternalAPIKeyName    string
	WebhookSigningKeyName string
	// OwnerUID/OwnerName identify the owning StreamMonitor custom
	// resource, so Kubernetes' garbage collector deletes the worker Pod
	// automatically when the StreamMonitor is deleted.
	OwnerUID  types.UID
	OwnerName string
}

// CreateWorkerPod creates a new worker pod for monitoring.
func (c *Client) CreateWorkerPod(ctx context.Context, params CreatePodParams) (*corev1.Pod, error) {
	podName := PodNamePrefix + params.MonitorID

	// Kubernetes rejects an ownerReference with an empty UID outright (the
	// garbage collector relies on the UID, not just the name, to identify
	// the owner unambiguously across delete/recreate). Fail fast here with
	// a clear error instead of letting the API server reject the Pod
	// create below with a much less obvious validation error.
	if params.OwnerUID == "" {
		return nil, fmt.Errorf("create worker pod: OwnerUID must not be empty (owner name %q)", params.OwnerName)
	}

	// Serialize config to JSON
	configJSON, err := json.Marshal(params.Config)
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}

	// Build environment variables
	envVars := []corev1.EnvVar{
		{Name: "MONITOR_ID", Value: params.MonitorID},
		{Name: "STREAM_URL", Value: params.StreamURL},
		{Name: "CALLBACK_URL", Value: params.CallbackURL},
		{Name: "WEBHOOK_URL", Value: params.WebhookURL},
		{Name: "CONFIG_JSON", Value: string(configJSON)},
	}
	// By default the worker only receives a token scoped to its own monitor,
	// never the gateway's master internal key. During a rolling upgrade from
	// a version that predates per-monitor tokens, legacyWorkerKey keeps
	// issuing the master key so not-yet-upgraded Gateway replicas still
	// accept worker callbacks.
	workerToken := monitortoken.Derive(params.InternalAPIKey, params.MonitorID)
	internalEnv := corev1.EnvVar{Name: "INTERNAL_API_KEY", Value: workerToken}
	if c.legacyWorkerKey {
		internalEnv = corev1.EnvVar{Name: "INTERNAL_API_KEY", Value: params.InternalAPIKey}
		if params.SecretsName != "" {
			internalKey := params.InternalAPIKeyName
			if internalKey == "" {
				internalKey = "internal-api-key"
			}
			internalEnv = corev1.EnvVar{
				Name: "INTERNAL_API_KEY",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: params.SecretsName},
						Key:                  internalKey,
					},
				},
			}
		}
	}
	if params.SecretsName != "" {
		signingKey := params.WebhookSigningKeyName
		if signingKey == "" {
			signingKey = "webhook-signing-key"
		}
		envVars = append(envVars,
			internalEnv,
			corev1.EnvVar{
				Name: "WEBHOOK_SIGNING_KEY",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: params.SecretsName},
						Key:                  signingKey,
					},
				},
			},
		)
	} else {
		envVars = append(envVars,
			internalEnv,
			corev1.EnvVar{Name: "WEBHOOK_SIGNING_KEY", Value: params.WebhookSigningKey},
		)
	}

	// Add proxy settings if configured. Per-call params win over the
	// client-wide worker defaults (WORKER_HTTP_PROXY / WORKER_HTTPS_PROXY).
	httpProxy, httpsProxy := params.HTTPProxy, params.HTTPSProxy
	if httpProxy == "" {
		httpProxy = c.workerHTTPProxy
	}
	if httpsProxy == "" {
		httpsProxy = c.workerHTTPSProxy
	}
	if httpProxy != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "HTTP_PROXY", Value: httpProxy})
	}
	if httpsProxy != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "HTTPS_PROXY", Value: httpsProxy})
	}

	if c.workerManifestMaxBytes > 0 {
		envVars = append(envVars, corev1.EnvVar{Name: "MANIFEST_MAX_BYTES", Value: strconv.FormatInt(c.workerManifestMaxBytes, 10)})
	}

	// Add metadata if present
	if params.Metadata != nil {
		envVars = append(envVars, corev1.EnvVar{Name: "METADATA_JSON", Value: string(params.Metadata)})
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: c.namespace,
			Labels: map[string]string{
				LabelApp:       LabelAppValue,
				LabelMonitorID: params.MonitorID,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1alpha1.SchemeGroupVersion.String(),
				Kind:               v1alpha1.Kind,
				Name:               params.OwnerName,
				UID:                params.OwnerUID,
				BlockOwnerDeletion: boolPtr(true),
				Controller:         boolPtr(true),
			}},
		},
		Spec: corev1.PodSpec{
			// The worker never talks to the Kubernetes API; don't expose a token
			// to a process that handles untrusted media.
			AutomountServiceAccountToken: boolPtr(false),
			// Budget on SIGTERM: in-flight analysis <=10s, stopped report <=5s,
			// webhook flush <=20s (see internal/worker shutdown* constants).
			TerminationGracePeriodSeconds: int64Ptr(60),
			SecurityContext: &corev1.PodSecurityContext{
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			RestartPolicy: corev1.RestartPolicyNever,
			Volumes: []corev1.Volume{
				{
					Name: "workdir",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
				{
					Name: "tmp",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name:  "monitor",
					Image: fmt.Sprintf("%s:%s", c.workerImage, c.workerTag),
					Env:   envVars,
					Ports: []corev1.ContainerPort{
						{ContainerPort: 8081, Protocol: corev1.ProtocolTCP},
					},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "workdir",
							MountPath: "/tmp/segments",
						},
						{
							Name:      "tmp",
							MountPath: "/tmp/worker",
						},
					},
					LivenessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/healthz",
								Port: intstr.FromInt(8081),
							},
						},
						InitialDelaySeconds: 10,
						PeriodSeconds:       30,
						TimeoutSeconds:      5,
						FailureThreshold:    3,
					},
					ReadinessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/readyz",
								Port: intstr.FromInt(8081),
							},
						},
						InitialDelaySeconds: 5,
						PeriodSeconds:       10,
						TimeoutSeconds:      5,
						FailureThreshold:    3,
					},
					SecurityContext: &corev1.SecurityContext{
						RunAsNonRoot:             boolPtr(true),
						RunAsUser:                int64Ptr(1000),
						RunAsGroup:               int64Ptr(1000),
						ReadOnlyRootFilesystem:   boolPtr(true),
						AllowPrivilegeEscalation: boolPtr(false),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:              resource.MustParse("100m"),
							corev1.ResourceMemory:           resource.MustParse("256Mi"),
							corev1.ResourceEphemeralStorage: resource.MustParse("256Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:              resource.MustParse("500m"),
							corev1.ResourceMemory:           resource.MustParse("512Mi"),
							corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
	}

	created, err := c.clientset.CoreV1().Pods(c.namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create pod: %w", err)
	}

	log.Info("worker pod created",
		zap.String("pod_name", podName),
		zap.String("monitor_id", params.MonitorID),
	)

	return created, nil
}

func int64Ptr(value int64) *int64 {
	return &value
}

func boolPtr(value bool) *bool {
	return &value
}

// GetGatewayInternalBaseURL returns the base URL for the gateway internal API.
func (c *Client) GetGatewayInternalBaseURL(ctx context.Context) (string, error) {
	services, err := c.clientset.CoreV1().Services(c.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/component=gateway",
	})
	if err != nil {
		return "", fmt.Errorf("list gateway services: %w", err)
	}
	if len(services.Items) == 0 {
		return "", fmt.Errorf("no gateway service found")
	}

	if len(services.Items) > 1 {
		log.Warn("multiple gateway services found, using first",
			zap.Int("count", len(services.Items)),
		)
	}

	service := services.Items[0]
	if len(service.Spec.Ports) == 0 {
		return "", fmt.Errorf("gateway service has no ports")
	}

	port := service.Spec.Ports[0].Port
	for _, svcPort := range service.Spec.Ports {
		if svcPort.Name == "http" {
			port = svcPort.Port
			break
		}
	}
	if port == 0 {
		return "", fmt.Errorf("gateway service port is zero")
	}

	return fmt.Sprintf("http://%s:%d", service.Name, port), nil
}

// DeleteWorkerPod deletes a worker pod.
func (c *Client) DeleteWorkerPod(ctx context.Context, monitorID string) error {
	podName := PodNamePrefix + monitorID

	err := c.clientset.CoreV1().Pods(c.namespace).Delete(ctx, podName, metav1.DeleteOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			log.Warn("pod not found for deletion", zap.String("pod_name", podName))
			return nil
		}
		return fmt.Errorf("delete pod: %w", err)
	}

	log.Info("worker pod deleted", zap.String("pod_name", podName))
	return nil
}

// GetWorkerPod retrieves a worker pod by monitor ID.
func (c *Client) GetWorkerPod(ctx context.Context, monitorID string) (*corev1.Pod, error) {
	podName := PodNamePrefix + monitorID

	pod, err := c.clientset.CoreV1().Pods(c.namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get pod: %w", err)
	}

	return pod, nil
}

// workerLabelSelector returns the label selector string for worker pods.
func workerLabelSelector() string {
	return fmt.Sprintf("%s=%s", LabelApp, LabelAppValue)
}

// listWorkerPodList returns the full PodList including metadata (ResourceVersion).
func (c *Client) listWorkerPodList(ctx context.Context) (*corev1.PodList, error) {
	list, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: workerLabelSelector(),
	})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	return list, nil
}

// ListWorkerPods lists all worker pods.
func (c *Client) ListWorkerPods(ctx context.Context) ([]corev1.Pod, error) {
	list, err := c.listWorkerPodList(ctx)
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// WatchWorkerPods starts a watch on worker pods from the given resource version.
func (c *Client) WatchWorkerPods(ctx context.Context, resourceVersion string) (watch.Interface, error) {
	watcher, err := c.clientset.CoreV1().Pods(c.namespace).Watch(ctx, metav1.ListOptions{
		LabelSelector:   workerLabelSelector(),
		ResourceVersion: resourceVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("watch pods: %w", err)
	}
	return watcher, nil
}

// IsPodRunning checks if a pod is in running state.
func (c *Client) IsPodRunning(pod *corev1.Pod) bool {
	return pod != nil && pod.Status.Phase == corev1.PodRunning
}

// IsPodFailed checks if a pod has failed.
func (c *Client) IsPodFailed(pod *corev1.Pod) bool {
	return pod != nil && pod.Status.Phase == corev1.PodFailed
}

// GetPodMonitorID extracts the monitor ID from a pod's labels.
func GetPodMonitorID(pod *corev1.Pod) string {
	if pod == nil || pod.Labels == nil {
		return ""
	}
	return pod.Labels[LabelMonitorID]
}

// WaitForPodReady waits for a pod to become ready.
func (c *Client) WaitForPodReady(ctx context.Context, monitorID string, timeout time.Duration) error {
	podName := PodNamePrefix + monitorID
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		pod, err := c.clientset.CoreV1().Pods(c.namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				time.Sleep(1 * time.Second)
				continue
			}
			return fmt.Errorf("get pod: %w", err)
		}

		if c.IsPodRunning(pod) {
			// Check if all containers are ready
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
					return nil
				}
			}
		}

		if c.IsPodFailed(pod) {
			return fmt.Errorf("pod failed")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	return fmt.Errorf("timeout waiting for pod to be ready")
}
