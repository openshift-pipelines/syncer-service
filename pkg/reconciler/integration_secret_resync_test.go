//go:build integration

package reconciler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	tektonversioned "github.com/tektoncd/pipeline/pkg/client/clientset/versioned"
	"go.uber.org/zap"
	"gotest.tools/v3/assert"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	"knative.dev/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"
	kueueversioned "sigs.k8s.io/kueue/client-go/clientset/versioned"
	kueueinformers "sigs.k8s.io/kueue/client-go/informers/externalversions"
)

const (
	intNS             = "builds"
	intKueueNamespace = "kueue-system"
	intClusterName    = "test-cluster"
	intPLRName        = "queued-run"
	intSecretName     = "git-auth"
	intKubeconfigName = "spoke-kubeconfig"

	annInstallationID = "pipelinesascode.tekton.dev/installation-id"
	annGitAuthSecret  = "pipelinesascode.tekton.dev/git-auth-secret"
	annTokenExpiry    = "pipelinesascode.tekton.dev/github-token-expiry"
	annRepoURL        = "pipelinesascode.tekton.dev/repository-url"
)

// The minimal CRDs the test needs: only the fields the syncer and the
// PaC-style admission webhook touch.
var intCRDs = map[string]string{
	"pipelineruns.tekton.dev": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: pipelineruns.tekton.dev
spec:
  group: tekton.dev
  scope: Namespaced
  names:
    plural: pipelineruns
    singular: pipelinerun
    kind: PipelineRun
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              status:
                type: string
`,
	"workloads.kueue.x-k8s.io": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: workloads.kueue.x-k8s.io
spec:
  group: kueue.x-k8s.io
  scope: Namespaced
  names:
    plural: workloads
    singular: workload
    kind: Workload
  versions:
  - name: v1beta1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              active:
                type: boolean
          status:
            type: object
            properties:
              clusterName:
                type: string
`,
	"multikueueclusters.kueue.x-k8s.io": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: multikueueclusters.kueue.x-k8s.io
spec:
  group: kueue.x-k8s.io
  scope: Cluster
  names:
    plural: multikueueclusters
    singular: multikueuecluster
    kind: MultiKueueCluster
  versions:
  - name: v1beta1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              kubeConfig:
                type: object
                properties:
                  locationType:
                    type: string
                  location:
                    type: string
`,
}

func writeCRDs(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(intCRDs[name]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// kubeconfigFromRestConfig renders a kubeconfig for the syncer to reach the
// spoke envtest API server.
func kubeconfigFromRestConfig(cfg *restclient.Config) ([]byte, error) {
	caData, certData, keyData := cfg.CAData, cfg.CertData, cfg.KeyData
	var err error
	if len(caData) == 0 && cfg.CAFile != "" {
		if caData, err = os.ReadFile(cfg.CAFile); err != nil {
			return nil, err
		}
	}
	if len(certData) == 0 && cfg.CertFile != "" {
		if certData, err = os.ReadFile(cfg.CertFile); err != nil {
			return nil, err
		}
	}
	if len(keyData) == 0 && cfg.KeyFile != "" {
		if keyData, err = os.ReadFile(cfg.KeyFile); err != nil {
			return nil, err
		}
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: %s
    certificate-authority-data: %s
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke
  name: spoke
current-context: spoke
users:
- name: spoke
  user:
    client-certificate-data: %s
    client-key-data: %s
`, cfg.Host, b64(caData), b64(certData), b64(keyData))), nil
}

// intWebhook mimics the admission side of
// tektoncd/pipelines-as-code#3105: when a queued PipelineRun is released,
// check the recorded GitHub App token expiry and refresh the git-auth
// Secret in place before allowing the release. A refresh failure denies
// the release (fail-closed).
type intWebhook struct {
	client kubernetes.Interface
}

func (w *intWebhook) refresh(ctx context.Context, req *admissionv1.AdmissionRequest) error {
	if req.Operation != admissionv1.Update || req.SubResource != "" {
		return nil
	}
	var old, next v1.PipelineRun
	if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
		return err
	}
	if err := json.Unmarshal(req.Object.Raw, &next); err != nil {
		return err
	}
	if old.Spec.Status != v1.PipelineRunSpecStatusPending {
		return nil
	}
	if next.Spec.Status != "" {
		return nil
	}
	annotations := old.GetAnnotations()
	if annotations[annInstallationID] == "" || annotations[annGitAuthSecret] == "" || annotations["pipelinesascode.tekton.dev/ghe-url"] != "" {
		return nil
	}
	if req.DryRun != nil && *req.DryRun {
		return nil
	}

	secret, err := w.client.CoreV1().Secrets(req.Namespace).Get(ctx, annotations[annGitAuthSecret], metav1.GetOptions{})
	if err != nil {
		return err
	}
	recorded := secret.Annotations[annTokenExpiry]
	if recorded == "" {
		return nil
	}
	expiry, err := time.Parse(time.RFC3339, recorded)
	if err != nil {
		return fmt.Errorf("invalid git auth token expiry")
	}
	if expiry.After(time.Now().Add(5 * time.Minute)) {
		return nil
	}
	owned := false
	for _, ref := range secret.OwnerReferences {
		if ref.Kind == "PipelineRun" && ref.Name == old.Name && ref.UID == old.UID {
			owned = true
			break
		}
	}
	if !owned {
		return fmt.Errorf("git auth Secret does not match queued PipelineRun")
	}

	updated := secret.DeepCopy()
	token := "fresh"
	updated.Data["git-provider-token"] = []byte(token)
	updated.Data[".git-credentials"] = []byte("https://git:" + token + "@github.com/owner/repo")
	updated.Annotations[annTokenExpiry] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	_, err = w.client.CoreV1().Secrets(req.Namespace).Update(ctx, updated, metav1.UpdateOptions{})
	return err
}

func startPaCWebhook(t *testing.T, hubConfig *restclient.Config) {
	t.Helper()

	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "integration-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	webhookClient, err := kubernetes.NewForConfig(hubConfig)
	if err != nil {
		t.Fatal(err)
	}
	webhook := &intWebhook{client: webhookClient}

	mux := http.NewServeMux()
	mux.HandleFunc("/validate", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		review := admissionv1.AdmissionReview{}
		if err := json.Unmarshal(body, &review); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		response := admissionv1.AdmissionResponse{
			UID:     review.Request.UID,
			Allowed: true,
		}
		if err := webhook.refresh(r.Context(), review.Request); err != nil {
			response.Allowed = false
			response.Result = &metav1.Status{Message: err.Error()}
		}
		review.Response = &response
		review.Request = nil
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(&review); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	server := &http.Server{
		Handler: mux,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{{Certificate: [][]byte{serverDER}, PrivateKey: serverKey}},
			MinVersion:   tls.VersionTLS12,
		},
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })

	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	fail := admissionregistrationv1.Fail
	noneOnDryRun := admissionregistrationv1.SideEffectClassNoneOnDryRun
	equivalent := admissionregistrationv1.Equivalent
	namespaced := admissionregistrationv1.NamespacedScope
	configuration := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "pac-queued-token-integration"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:                    "queued-token.pipelinesascode.test",
			AdmissionReviewVersions: []string{"v1"},
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				URL:      ptrToStr("https://" + listener.Addr().String() + "/validate"),
				CABundle: caBundle,
			},
			FailurePolicy:  &fail,
			MatchPolicy:    &equivalent,
			SideEffects:    &noneOnDryRun,
			TimeoutSeconds: ptrToInt32(30),
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"tekton.dev"},
					APIVersions: []string{"v1"},
					Resources:   []string{"pipelineruns"},
					Scope:       &namespaced,
				},
			}},
			// Same gating as PaC: only the release transition of a
			// GitHub-App-backed run reaches the handler.
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name: "release",
					Expression: "has(oldObject.spec.status) && oldObject.spec.status == 'PipelineRunPending' && " +
						"(!has(object.spec.status) || object.spec.status == '')",
				},
				{
					Name: "github-app",
					Expression: "has(oldObject.metadata.annotations) && " +
						"'" + annInstallationID + "' in oldObject.metadata.annotations && " +
						"'" + annGitAuthSecret + "' in oldObject.metadata.annotations && " +
						"!('" + "pipelinesascode.tekton.dev/ghe-url" + "' in oldObject.metadata.annotations)",
				},
			},
		}},
	}
	if _, err := webhookClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().
		Create(context.Background(), configuration, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func ptrToStr(s string) *string { return &s }
func ptrToInt32(i int32) *int32 { return &i }

func eventually(t *testing.T, what string, timeout time.Duration, check func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, err := check()
		if err == nil && ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %v", what, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestIntegrationPaCTokenRefreshReachesSpoke runs the syncer against real
// API servers (envtest) for both hub and spoke, installs an admission
// webhook that reproduces the queued-token refresh from
// tektoncd/pipelines-as-code#3105, and verifies the full release flow:
//
//  1. The queued run's near-expiry token is copied to the spoke.
//  2. Releasing the run (clearing spec.status) triggers the webhook, which
//     refreshes the hub git-auth Secret mid-admission.
//  3. The hub Secret watch re-enqueues the Workload and the spoke copy
//     converges to the fresh token before the run would clone.
//
// On the pre-fix code (no hub Secret watch), step 3 never happens: the
// final poll below times out with the stale token on the spoke.
func TestIntegrationPaCTokenRefreshReachesSpoke(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	hubEnv := &envtest.Environment{CRDDirectoryPaths: []string{writeCRDs(t,
		"pipelineruns.tekton.dev", "workloads.kueue.x-k8s.io", "multikueueclusters.kueue.x-k8s.io")}}
	hubConfig, err := hubEnv.Start()
	if err != nil {
		t.Fatalf("starting hub envtest: %v", err)
	}
	t.Cleanup(func() { _ = hubEnv.Stop() })

	spokeEnv := &envtest.Environment{CRDDirectoryPaths: []string{writeCRDs(t, "pipelineruns.tekton.dev")}}
	spokeConfig, err := spokeEnv.Start()
	if err != nil {
		t.Fatalf("starting spoke envtest: %v", err)
	}
	t.Cleanup(func() { _ = spokeEnv.Stop() })

	startPaCWebhook(t, hubConfig)

	hubKube, err := kubernetes.NewForConfig(hubConfig)
	if err != nil {
		t.Fatal(err)
	}
	spokeKube, err := kubernetes.NewForConfig(spokeConfig)
	if err != nil {
		t.Fatal(err)
	}
	hubTekton, err := tektonversioned.NewForConfig(hubConfig)
	if err != nil {
		t.Fatal(err)
	}
	spokeTekton, err := tektonversioned.NewForConfig(spokeConfig)
	if err != nil {
		t.Fatal(err)
	}
	kueueClient, err := kueueversioned.NewForConfig(hubConfig)
	if err != nil {
		t.Fatal(err)
	}

	// Namespaces.
	for _, namespace := range []string{intNS, intKueueNamespace} {
		if _, err := hubKube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := spokeKube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: intNS},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Spoke cluster connection: kubeconfig Secret + MultiKueueCluster.
	spokeKubeconfig, err := kubeconfigFromRestConfig(spokeConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hubKube.CoreV1().Secrets(intKueueNamespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: intKubeconfigName, Namespace: intKueueNamespace},
		Data:       map[string][]byte{"kubeconfig": spokeKubeconfig},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kueueClient.KueueV1beta1().MultiKueueClusters().Create(ctx, &kueuev1beta1.MultiKueueCluster{
		ObjectMeta: metav1.ObjectMeta{Name: intClusterName},
		Spec: kueuev1beta1.MultiKueueClusterSpec{
			KubeConfig: kueuev1beta1.KubeConfig{
				LocationType: kueuev1beta1.SecretLocationType,
				Location:     intKubeconfigName,
			},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Run the syncer controller against the real hub.
	kueueInformer := kueueinformers.NewSharedInformerFactory(kueueClient, 0)
	workloadInformer := kueueInformer.Kueue().V1beta1().Workloads()
	secretIndex := newSecretWatcherIndex()
	logger := zap.NewNop().Sugar()
	r := &Reconciler{
		logger:         logger,
		hubKubeClient:  hubKube,
		workloadLister: workloadInformer.Lister(),
		kueueClient:    kueueClient,
		kueueNamespace: intKueueNamespace,
		secretIndex:    secretIndex,
	}
	impl := controller.NewContext(ctx, r, controller.ControllerOptions{
		Logger:        logger,
		WorkQueueName: "integration-syncer",
	})
	if _, err := workloadInformer.Informer().AddEventHandler(controller.HandleAll(checkOwnerAndEnqueue(impl))); err != nil {
		t.Fatal(err)
	}
	kubeInformer := kubeinformers.NewSharedInformerFactory(hubKube, 0)
	secretInformer := kubeInformer.Core().V1().Secrets()
	if os.Getenv("TEST_DISABLE_SECRET_WATCH") == "" {
		if _, err := secretInformer.Informer().AddEventHandler(secretChangeEnqueue(secretIndex, impl.EnqueueKey)); err != nil {
			t.Fatal(err)
		}
	}
	kueueInformer.Start(ctx.Done())
	kubeInformer.Start(ctx.Done())
	go func() { _ = impl.Run(ctx) }()

	// Spoke PipelineRun (created by MultiKueue in production).
	spokePLR := &v1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        intPLRName,
			Namespace:   intNS,
			Annotations: map[string]string{gitAuthSecret: intSecretName},
		},
	}
	if _, err := spokeTekton.TektonV1().PipelineRuns(intNS).Create(ctx, spokePLR, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Hub PipelineRun, queued with a near-expiry GitHub App token.
	hubPLR := &v1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      intPLRName,
			Namespace: intNS,
			Annotations: map[string]string{
				annInstallationID: "1",
				annGitAuthSecret:  intSecretName,
				annRepoURL:        "https://github.com/owner/repo",
			},
		},
		Spec: v1.PipelineRunSpec{Status: v1.PipelineRunSpecStatusPending},
	}
	hubPLR, err = hubTekton.TektonV1().PipelineRuns(intNS).Create(ctx, hubPLR, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if _, err := hubKube.CoreV1().Secrets(intNS).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      intSecretName,
			Namespace: intNS,
			Annotations: map[string]string{
				annTokenExpiry: expired,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "tekton.dev/v1",
				Kind:       "PipelineRun",
				Name:       hubPLR.Name,
				UID:        hubPLR.UID,
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"git-provider-token": []byte("expired"),
			".git-credentials":   []byte("https://git:expired@github.com/owner/repo"),
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Admitted Workload: the syncer copies the secret to the spoke.
	workload := &kueuev1beta1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "queued-workload",
			Namespace: intNS,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "tekton.dev/v1",
				Kind:       "PipelineRun",
				Name:       hubPLR.Name,
				UID:        hubPLR.UID,
				Controller: ptrTo(true),
			}},
		},
		Status: kueuev1beta1.WorkloadStatus{ClusterName: ptrTo(intClusterName)},
	}
	if _, err := kueueClient.KueueV1beta1().Workloads(intNS).Create(ctx, workload, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	spokeSecretToken := func() (string, error) {
		secret, err := spokeKube.CoreV1().Secrets(intNS).Get(ctx, intSecretName, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		return string(secret.Data["git-provider-token"]), nil
	}

	// 1. Admission: stale token copied to the spoke.
	eventually(t, "initial spoke copy", 20*time.Second, func() (bool, error) {
		token, err := spokeSecretToken()
		return err == nil && token == "expired", err
	})

	// 2. Release the queued run; the webhook refreshes the hub Secret
	//    inside the admission call, before the update persists.
	current, err := hubTekton.TektonV1().PipelineRuns(intNS).Get(ctx, intPLRName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current.Spec.Status = ""
	if _, err := hubTekton.TektonV1().PipelineRuns(intNS).Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("releasing the queued PipelineRun: %v", err)
	}

	hubSecret, err := hubKube.CoreV1().Secrets(intNS).Get(ctx, intSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, string(hubSecret.Data["git-provider-token"]), "fresh")

	// 3. The Secret watch re-enqueues the Workload and the spoke copy
	//    converges to the fresh token. On pre-fix code this poll times out.
	eventually(t, "refreshed spoke copy", 20*time.Second, func() (bool, error) {
		token, err := spokeSecretToken()
		return err == nil && token == "fresh", err
	})
}
