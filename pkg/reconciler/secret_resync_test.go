package reconciler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"go.uber.org/zap"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"
	kueuefake "sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	kueueinformers "sigs.k8s.io/kueue/client-go/informers/externalversions"
)

func zapNopLogger() *zap.SugaredLogger { return zap.NewNop().Sugar() }

var pbSerializer = protobuf.NewSerializer(kubescheme.Scheme, kubescheme.Scheme)

const (
	hubWorkloadKey  = "test-namespace/test-workload"
	spokeNamespace  = "test-namespace"
	spokePLRName    = "test-pipeline-run"
	spokePLRUID     = "spoke-pipeline-run-uid"
	gitAuthSecretNm = "git-auth"
	spokeKubeconfig = "spoke-kubeconfig"
)

// spokeAPI is a minimal fake spoke cluster API server: just enough of the
// Kubernetes and Tekton REST surface for the syncer to read the PipelineRun
// and create/update the git-auth Secret.
type spokeAPI struct {
	server       *httptest.Server
	mu           sync.Mutex
	secrets      map[string]*corev1.Secret
	pipelineRuns map[string]*v1.PipelineRun
}

func newSpokeAPI(t *testing.T) *spokeAPI {
	t.Helper()
	s := &spokeAPI{
		secrets:      map[string]*corev1.Secret{},
		pipelineRuns: map[string]*v1.PipelineRun{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/tekton.dev/v1/namespaces/{namespace}/pipelineruns/{name}", s.getPipelineRun)
	mux.HandleFunc("POST /api/v1/namespaces/{namespace}/secrets", s.createSecret)
	mux.HandleFunc("GET /api/v1/namespaces/{namespace}/secrets/{name}", s.getSecret)
	mux.HandleFunc("PUT /api/v1/namespaces/{namespace}/secrets/{name}", s.updateSecret)
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *spokeAPI) kubeconfig() []byte {
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: %s
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke
  name: spoke
current-context: spoke
users:
- name: spoke
  user: {}
`, s.server.URL))
}

func (s *spokeAPI) addPipelineRun(plr *v1.PipelineRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	plr = plr.DeepCopy()
	plr.APIVersion = "tekton.dev/v1"
	plr.Kind = "PipelineRun"
	s.pipelineRuns[plr.Namespace+"/"+plr.Name] = plr
}

func (s *spokeAPI) secretToken(namespace, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	secret, ok := s.secrets[namespace+"/"+name]
	if !ok {
		return ""
	}
	return string(secret.Data["git-provider-token"])
}

func (s *spokeAPI) secret(namespace, name string) *corev1.Secret {
	s.mu.Lock()
	defer s.mu.Unlock()
	if secret, ok := s.secrets[namespace+"/"+name]; ok {
		return secret.DeepCopy()
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, obj interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(obj); err != nil {
		panic(err)
	}
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason, message string) {
	writeJSON(w, code, &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   metav1.StatusFailure,
		Code:     int32(code),
		Reason:   reason,
		Message:  message,
	})
}

func (s *spokeAPI) getPipelineRun(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	plr, ok := s.pipelineRuns[r.PathValue("namespace")+"/"+r.PathValue("name")]
	if !ok {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "pipelinerun not found")
		return
	}
	writeJSON(w, http.StatusOK, plr)
}

func decodeSecretBody(r *http.Request) (*corev1.Secret, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	// Newer client-go sends core-resource bodies as Kubernetes protobuf
	// ("application/vnd.kubernetes.protobuf"); the framed prefix and the
	// runtime.Unknown wrapper are handled by the serializer.
	if strings.Contains(r.Header.Get("Content-Type"), "protobuf") {
		if _, _, err := pbSerializer.Decode(body, nil, secret); err != nil {
			return nil, err
		}
		return secret, nil
	}
	if err := json.Unmarshal(body, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

func (s *spokeAPI) createSecret(w http.ResponseWriter, r *http.Request) {
	secret, err := decodeSecretBody(r)
	if err != nil {
		writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := r.PathValue("namespace") + "/" + secret.Name
	if _, exists := s.secrets[key]; exists {
		writeStatus(w, http.StatusConflict, metav1.StatusReasonAlreadyExists, "secret already exists")
		return
	}
	stored := secret.DeepCopy()
	stored.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	s.secrets[key] = stored
	writeJSON(w, http.StatusCreated, stored)
}

func (s *spokeAPI) getSecret(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	secret, ok := s.secrets[r.PathValue("namespace")+"/"+r.PathValue("name")]
	if !ok {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "secret not found")
		return
	}
	writeJSON(w, http.StatusOK, secret)
}

func (s *spokeAPI) updateSecret(w http.ResponseWriter, r *http.Request) {
	secret, err := decodeSecretBody(r)
	if err != nil {
		writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := r.PathValue("namespace") + "/" + secret.Name
	if _, ok := s.secrets[key]; !ok {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "secret not found")
		return
	}
	stored := secret.DeepCopy()
	stored.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	s.secrets[key] = stored
	writeJSON(w, http.StatusOK, stored)
}

func waitForCacheSync(t *testing.T, hasSynced func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !hasSynced() {
		if time.Now().After(deadline) {
			t.Fatal("informer cache did not sync")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newGitAuthSecret(namespace, token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gitAuthSecretNm,
			Namespace: namespace,
			Annotations: map[string]string{
				"pipelinesascode.tekton.dev/github-token-expiry": time.Now().Add(-time.Hour).Format(time.RFC3339),
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "tekton.dev/v1",
				Kind:       "PipelineRun",
				Name:       spokePLRName,
				UID:        "hub-pipeline-run-uid",
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"git-provider-token": []byte(token),
			".git-credentials":   []byte("https://git:" + token + "@github.com/owner/repo"),
		},
	}
}

func admittedWorkload() *kueuev1beta1.Workload {
	return &kueuev1beta1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-workload",
			Namespace: spokeNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "tekton.dev/v1",
				Kind:       "PipelineRun",
				Name:       spokePLRName,
				UID:        "hub-pipeline-run-uid",
				Controller: ptrTo(true),
			}},
		},
		Status: kueuev1beta1.WorkloadStatus{
			ClusterName: ptrTo(testClusterName),
		},
	}
}

func ptrTo[T any](v T) *T { return &v }

// TestSecretRefreshReachesSpoke reproduces the race between the PaC queued
// token refresh (tektoncd/pipelines-as-code#3105) and the hub-to-spoke
// secret sync:
//
//  1. The syncer copies the git-auth Secret (token "expired") to the spoke.
//  2. PaC refreshes the hub Secret (token "fresh") while the PipelineRun is
//     released from the queue. No Workload event follows this write.
//  3. Without the hub Secret watch, the spoke copy would keep the stale
//     token forever — that is the bug.
//  4. With the watch, the Secret update re-enqueues the Workload and the
//     next reconcile converges the spoke copy to the fresh token.
func TestSecretRefreshReachesSpoke(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	spoke := newSpokeAPI(t)
	spoke.addPipelineRun(&v1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      spokePLRName,
			Namespace: spokeNamespace,
			UID:       spokePLRUID,
			Annotations: map[string]string{
				gitAuthSecret: gitAuthSecretNm,
			},
		},
	})

	hub := fake.NewSimpleClientset(
		newGitAuthSecret(spokeNamespace, "expired"),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      spokeKubeconfig,
				Namespace: testKueueNamespace,
			},
			Data: map[string][]byte{"kubeconfig": spoke.kubeconfig()},
		},
	)
	kueue := kueuefake.NewSimpleClientset(
		admittedWorkload(),
		&kueuev1beta1.MultiKueueCluster{
			ObjectMeta: metav1.ObjectMeta{Name: testClusterName},
			Spec: kueuev1beta1.MultiKueueClusterSpec{
				KubeConfig: kueuev1beta1.KubeConfig{
					LocationType: kueuev1beta1.SecretLocationType,
					Location:     spokeKubeconfig,
				},
			},
		},
	)

	kueueInformer := kueueinformers.NewSharedInformerFactory(kueue, 0)
	workloadInformer := kueueInformer.Kueue().V1beta1().Workloads()
	// Register the informer before Start: it is added to the factory lazily
	// on first Informer() call.
	_ = workloadInformer.Informer()
	kueueInformer.Start(ctx.Done())

	index := newSecretWatcherIndex()
	enqueued := make(chan types.NamespacedName, 16)
	secretFactory := informers.NewSharedInformerFactory(hub, 0)
	secretInformer := secretFactory.Core().V1().Secrets()
	if _, err := secretInformer.Informer().AddEventHandler(secretChangeEnqueue(index, func(key types.NamespacedName) {
		select {
		case enqueued <- key:
		default:
		}
	})); err != nil {
		t.Fatal(err)
	}
	secretFactory.Start(ctx.Done())

	waitForCacheSync(t, workloadInformer.Informer().HasSynced)
	waitForCacheSync(t, secretInformer.Informer().HasSynced)

	r := &Reconciler{
		logger:         zapNopLogger(),
		hubKubeClient:  hub,
		workloadLister: workloadInformer.Lister(),
		kueueClient:    kueue,
		kueueNamespace: testKueueNamespace,
		secretIndex:    index,
	}

	// 1. Admission: the syncer copies the (near-expiry) token to the spoke.
	assert.NilError(t, r.Reconcile(ctx, hubWorkloadKey))
	assert.Equal(t, spoke.secretToken(spokeNamespace, gitAuthSecretNm), "expired")
	assert.Equal(t, string(spoke.secret(spokeNamespace, gitAuthSecretNm).OwnerReferences[0].UID), spokePLRUID)

	// 2. PaC refreshes the hub Secret payload at release time. There is no
	//    Workload event tied to this write.
	fresh := newGitAuthSecret(spokeNamespace, "fresh")
	_, err := hub.CoreV1().Secrets(spokeNamespace).Update(ctx, fresh, metav1.UpdateOptions{})
	assert.NilError(t, err)

	// 3. Bug reproduced: without the Secret watch nothing re-triggers the
	//    copy, so the spoke keeps the stale token. (Before the fix, the
	//    receive below would block forever and this value would be final.)
	assert.Equal(t, spoke.secretToken(spokeNamespace, gitAuthSecretNm), "expired")

	// 4. The fix: the Secret informer re-enqueues the owning Workload.
	select {
	case key := <-enqueued:
		assert.Equal(t, key.String(), hubWorkloadKey)
	case <-time.After(5 * time.Second):
		t.Fatal("secret change did not re-enqueue the workload")
	}
	assert.NilError(t, r.Reconcile(ctx, hubWorkloadKey))
	assert.Equal(t, spoke.secretToken(spokeNamespace, gitAuthSecretNm), "fresh")

	// Metadata-only hub changes must not re-enqueue: the spoke copy only
	// mirrors the payload.
	before := len(enqueued)
	annotated := fresh.DeepCopy()
	annotated.Annotations["pipelinesascode.tekton.dev/github-token-expiry"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	_, err = hub.CoreV1().Secrets(spokeNamespace).Update(ctx, annotated, metav1.UpdateOptions{})
	assert.NilError(t, err)
	deadline := time.Now().Add(2 * time.Second)
	for len(enqueued) == before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.Equal(t, len(enqueued), before, "metadata-only update must not re-enqueue")
}
