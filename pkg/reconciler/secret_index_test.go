package reconciler

import (
	"sync"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func nsn(namespace, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: namespace, Name: name}
}

func secretWithPayload(namespace, name, token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"git-provider-token": []byte(token)},
	}
}

func TestSecretWatcherIndex(t *testing.T) {
	workloadA := nsn("ns", "workload-a")
	workloadB := nsn("ns", "workload-b")
	secret := nsn("ns", "git-auth")

	t.Run("associate and look up", func(t *testing.T) {
		index := newSecretWatcherIndex()
		index.associate(workloadA, secret)
		index.associate(workloadB, secret)
		assert.DeepEqual(t, index.workloadsFor(secret), []types.NamespacedName{workloadA, workloadB})
		assert.Assert(t, index.workloadsFor(nsn("ns", "unknown")) == nil)
	})

	t.Run("dissociate removes a single workload", func(t *testing.T) {
		index := newSecretWatcherIndex()
		index.associate(workloadA, secret)
		index.associate(workloadB, secret)
		index.dissociate(workloadA)
		assert.DeepEqual(t, index.workloadsFor(secret), []types.NamespacedName{workloadB})
	})

	t.Run("dissociate drops empty secret entry", func(t *testing.T) {
		index := newSecretWatcherIndex()
		index.associate(workloadA, secret)
		index.dissociate(workloadA)
		assert.Assert(t, index.workloadsFor(secret) == nil)
	})

	t.Run("dissociate unknown workload is a no-op", func(t *testing.T) {
		index := newSecretWatcherIndex()
		index.dissociate(workloadA)
		assert.Assert(t, index.workloadsFor(secret) == nil)
	})

	t.Run("re-associate replaces the previous secret", func(t *testing.T) {
		index := newSecretWatcherIndex()
		other := nsn("ns", "other-auth")
		index.associate(workloadA, secret)
		index.associate(workloadA, other)
		assert.Assert(t, index.workloadsFor(secret) == nil)
		assert.DeepEqual(t, index.workloadsFor(other), []types.NamespacedName{workloadA})
	})

	t.Run("concurrent access", func(t *testing.T) {
		index := newSecretWatcherIndex()
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				index.associate(nsn("ns", "workload"), nsn("ns", "git-auth"))
				index.workloadsFor(nsn("ns", "git-auth"))
				if i%2 == 0 {
					index.dissociate(nsn("ns", "workload"))
				}
			}(i)
		}
		wg.Wait()
	})
}

func TestAffectedWorkloads(t *testing.T) {
	workload := nsn("ns", "workload")
	secretKey := nsn("ns", "git-auth")

	index := newSecretWatcherIndex()
	index.associate(workload, secretKey)

	t.Run("payload change re-enqueues the workload", func(t *testing.T) {
		oldSecret := secretWithPayload("ns", "git-auth", "expired")
		newSecret := secretWithPayload("ns", "git-auth", "fresh")
		assert.DeepEqual(t, index.affectedWorkloads(oldSecret, newSecret), []types.NamespacedName{workload})
	})

	t.Run("type change re-enqueues the workload", func(t *testing.T) {
		oldSecret := secretWithPayload("ns", "git-auth", "same")
		newSecret := secretWithPayload("ns", "git-auth", "same")
		newSecret.Type = corev1.SecretTypeBasicAuth
		assert.DeepEqual(t, index.affectedWorkloads(oldSecret, newSecret), []types.NamespacedName{workload})
	})

	t.Run("metadata-only change is ignored", func(t *testing.T) {
		oldSecret := secretWithPayload("ns", "git-auth", "same")
		newSecret := secretWithPayload("ns", "git-auth", "same")
		newSecret.Annotations = map[string]string{
			"pipelinesascode.tekton.dev/github-token-expiry": "2026-12-15T12:00:00Z",
		}
		assert.Assert(t, index.affectedWorkloads(oldSecret, newSecret) == nil)
	})

	t.Run("no change is ignored", func(t *testing.T) {
		oldSecret := secretWithPayload("ns", "git-auth", "same")
		newSecret := secretWithPayload("ns", "git-auth", "same")
		assert.Assert(t, index.affectedWorkloads(oldSecret, newSecret) == nil)
	})

	t.Run("addition enqueues associated workloads", func(t *testing.T) {
		added := secretWithPayload("ns", "git-auth", "fresh")
		assert.DeepEqual(t, index.affectedWorkloads(nil, added), []types.NamespacedName{workload})
	})

	t.Run("addition of an untracked secret is ignored", func(t *testing.T) {
		added := secretWithPayload("ns", "untracked", "fresh")
		assert.Assert(t, index.affectedWorkloads(nil, added) == nil)
	})

	t.Run("non-secret objects are ignored", func(t *testing.T) {
		assert.Assert(t, index.affectedWorkloads(nil, "not-a-secret") == nil)
		assert.Assert(t, index.affectedWorkloads("not-a-secret", "not-a-secret") == nil)
	})
}

func TestReconcilerSecretIndexGuards(t *testing.T) {
	// A Reconciler without an index (as built by unit tests) must not panic.
	r := &Reconciler{}
	r.associateSecret(nsn("ns", "workload"), nsn("ns", "git-auth"))
	r.dissociateSecret(nsn("ns", "workload"))

	// With an index, associate/dissociate round-trips through the helpers.
	r = &Reconciler{secretIndex: newSecretWatcherIndex()}
	r.associateSecret(nsn("ns", "workload"), nsn("ns", "git-auth"))
	assert.DeepEqual(t, r.secretIndex.workloadsFor(nsn("ns", "git-auth")), []types.NamespacedName{nsn("ns", "workload")})
	r.dissociateSecret(nsn("ns", "workload"))
	assert.Assert(t, r.secretIndex.workloadsFor(nsn("ns", "git-auth")) == nil)
}
