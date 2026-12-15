package reconciler

import (
	"sort"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

// secretWatcherIndex maps hub Secrets to the Workloads whose spoke copies
// depend on them. Reconcile associates a Workload with its git-auth Secret
// before syncing it to the spoke cluster; the controller's hub Secret
// informer consults the index when a Secret changes and re-enqueues the
// affected Workloads so their spoke copies converge. This closes the gap
// where a Secret is updated after the first copy (for example Pipelines as
// Code refreshing an expired GitHub App token in the git-auth Secret right
// when a queued PipelineRun is released), since Workload events alone never
// re-trigger the copy.
type secretWatcherIndex struct {
	mu         sync.RWMutex
	bySecret   map[types.NamespacedName]map[types.NamespacedName]struct{}
	byWorkload map[types.NamespacedName]types.NamespacedName
}

func newSecretWatcherIndex() *secretWatcherIndex {
	return &secretWatcherIndex{
		bySecret:   map[types.NamespacedName]map[types.NamespacedName]struct{}{},
		byWorkload: map[types.NamespacedName]types.NamespacedName{},
	}
}

// associate records that the Workload's hub-to-spoke sync reads the Secret.
// A Workload tracks at most one Secret; re-associating replaces the
// previous one.
func (i *secretWatcherIndex) associate(workload, secret types.NamespacedName) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if previous, ok := i.byWorkload[workload]; ok && previous != secret {
		delete(i.bySecret[previous], workload)
		if len(i.bySecret[previous]) == 0 {
			delete(i.bySecret, previous)
		}
	}
	workloads, ok := i.bySecret[secret]
	if !ok {
		workloads = map[types.NamespacedName]struct{}{}
		i.bySecret[secret] = workloads
	}
	workloads[workload] = struct{}{}
	i.byWorkload[workload] = secret
}

// dissociate drops any association held for the Workload.
func (i *secretWatcherIndex) dissociate(workload types.NamespacedName) {
	i.mu.Lock()
	defer i.mu.Unlock()

	secret, ok := i.byWorkload[workload]
	if !ok {
		return
	}
	delete(i.byWorkload, workload)
	workloads := i.bySecret[secret]
	delete(workloads, workload)
	if len(workloads) == 0 {
		delete(i.bySecret, secret)
	}
}

// workloadsFor returns the Workloads associated with the Secret, sorted for
// deterministic behavior.
func (i *secretWatcherIndex) workloadsFor(secret types.NamespacedName) []types.NamespacedName {
	i.mu.RLock()
	defer i.mu.RUnlock()

	workloads := i.bySecret[secret]
	if len(workloads) == 0 {
		return nil
	}
	keys := make([]types.NamespacedName, 0, len(workloads))
	for workload := range workloads {
		keys = append(keys, workload)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].Namespace != keys[b].Namespace {
			return keys[a].Namespace < keys[b].Namespace
		}
		return keys[a].Name < keys[b].Name
	})
	return keys
}

// affectedWorkloads returns the Workloads to re-enqueue after a hub Secret
// informer event. oldObj may be nil for additions. Only payload changes
// (Data or Type) count; label or annotation-only updates are ignored
// because the spoke copy only mirrors the payload.
func (i *secretWatcherIndex) affectedWorkloads(oldObj, newObj interface{}) []types.NamespacedName {
	newSecret, ok := newObj.(*corev1.Secret)
	if !ok {
		return nil
	}
	if oldSecret, ok := oldObj.(*corev1.Secret); ok {
		if oldSecret.Type == newSecret.Type && equality.Semantic.DeepEqual(oldSecret.Data, newSecret.Data) {
			return nil
		}
	}
	return i.workloadsFor(types.NamespacedName{
		Namespace: newSecret.Namespace,
		Name:      newSecret.Name,
	})
}

// secretChangeEnqueue returns a hub Secret informer handler that enqueues
// the Workloads whose spoke copies depend on a Secret whose payload
// changed. enqueue is the controller work-queue enqueue.
func secretChangeEnqueue(index *secretWatcherIndex, enqueue func(types.NamespacedName)) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			for _, workload := range index.affectedWorkloads(nil, obj) {
				enqueue(workload)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			for _, workload := range index.affectedWorkloads(oldObj, newObj) {
				enqueue(workload)
			}
		},
	}
}
