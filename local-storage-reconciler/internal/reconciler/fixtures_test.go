package reconciler

import (
	"fmt"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/config"
)

const (
	testNS  = "monitoring"
	testSet = "prometheus-prometheus"
)

var (
	pvCreated  = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	nodeBefore = pvCreated.Add(-24 * time.Hour)
	nodeAfter  = pvCreated.Add(time.Hour)
)

func ptrTo[T any](v T) *T { return &v }

func testConfig(dryRun, allowSingle bool) config.Config {
	return config.Config{Namespace: testNS, StatefulSetName: testSet, ClaimTemplate: "data", DryRun: dryRun, AllowSingleReplica: allowSingle}
}

// world is a consistent cluster: every ordinal has a Ready pod on its own
// node, bound through a local-path PV created after that node registered.
// A nil entry means the object does not exist.
type world struct {
	set    *appsv1.StatefulSet
	pods   []*corev1.Pod
	claims []*corev1.PersistentVolumeClaim
	pvs    []*corev1.PersistentVolume
	nodes  []*corev1.Node
}

func newWorld(replicas int) *world {
	w := &world{set: &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: testSet, Namespace: testNS, UID: "set-uid", ResourceVersion: "5"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptrTo(int32(replicas)),
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data"},
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: ptrTo(StorageClass),
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				},
			}},
		},
	}}
	for i := range replicas {
		node := "node-" + strconv.Itoa(i)
		w.nodes = append(w.nodes, newNode(node, types.UID("node-uid-"+strconv.Itoa(i)), nodeBefore))
		w.claims = append(w.claims, newClaim(i, types.UID("claim-uid-"+strconv.Itoa(i)), "pv-"+strconv.Itoa(i)))
		w.pvs = append(w.pvs, newVolume(w.claims[i], node, pvCreated))
		w.pods = append(w.pods, newPod(w.set, i, types.UID("pod-uid-"+strconv.Itoa(i)), node))
	}
	return w
}

func newNode(name string, uid types.UID, created time.Time) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid, ResourceVersion: "7",
			CreationTimestamp: metav1.NewTime(created), Labels: map[string]string{HostnameLabel: name}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
}

func newClaim(ordinal int, uid types.UID, volume string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName("data", podName(testSet, ordinal)), Namespace: testNS, UID: uid,
			ResourceVersion: "11", Finalizers: []string{"kubernetes.io/pvc-protection"}},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptrTo(StorageClass),
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeName:       volume,
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

func newVolume(claim *corev1.PersistentVolumeClaim, node string, created time.Time) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Spec.VolumeName, UID: types.UID("uid-" + claim.Spec.VolumeName),
			ResourceVersion: "13", CreationTimestamp: metav1.NewTime(created)},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName:              StorageClass,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{
				Path: "/var/lib/rancher/k3s/storage/" + claim.Spec.VolumeName, Type: ptrTo(corev1.HostPathDirectoryOrCreate)}},
			ClaimRef: &corev1.ObjectReference{Kind: "PersistentVolumeClaim", APIVersion: "v1",
				Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: HostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}},
			}}}},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
}

func newPod(set *appsv1.StatefulSet, ordinal int, uid types.UID, node string) *corev1.Pod {
	name := podName(set.Name, ordinal)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, UID: uid, ResourceVersion: "17",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: set.Name, UID: set.UID,
				Controller: ptrTo(true), BlockOwnerDeletion: ptrTo(true)}}},
		Spec: corev1.PodSpec{
			NodeName: node,
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName("data", name)}}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

// loseNode makes ordinal i a node-loss candidate: its node is deleted
// (missing) or re-registered after the PV (recreated), and its pod is the
// unschedulable replacement the StatefulSet controller creates.
func (w *world) loseNode(i int, recreated bool) {
	if recreated {
		w.nodes[i] = newNode(w.nodes[i].Name, "new-node-uid-"+types.UID(strconv.Itoa(i)), nodeAfter)
	} else {
		w.nodes[i] = nil
	}
	w.pods[i].UID = "pending-pod-uid-" + types.UID(strconv.Itoa(i))
	w.pods[i].Spec.NodeName = ""
	w.pods[i].Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"},
	}}
}

func (w *world) objects() []runtime.Object {
	var objs []runtime.Object
	if w.set != nil {
		objs = append(objs, w.set)
	}
	for _, o := range w.pods {
		if o != nil {
			objs = append(objs, o)
		}
	}
	for _, o := range w.claims {
		if o != nil {
			objs = append(objs, o)
		}
	}
	for _, o := range w.pvs {
		if o != nil {
			objs = append(objs, o)
		}
	}
	for _, o := range w.nodes {
		if o != nil {
			objs = append(objs, o)
		}
	}
	return objs
}

// observation builds what observe would read from this world, by name.
func (w *world) observation(cfg config.Config) Observation {
	obs := Observation{Set: w.set}
	replicas, verdict := assessSet(cfg, w.set)
	if verdict != nil {
		return obs
	}
	for i := range int(replicas) {
		o := OrdinalObservation{Ordinal: i, PodName: podName(testSet, i)}
		o.ClaimName = claimName("data", o.PodName)
		o.Pod = findByName(w.pods, o.PodName)
		o.Claim = findByName(w.claims, o.ClaimName)
		if o.Claim != nil && o.Claim.Spec.VolumeName != "" {
			o.Volume = findByName(w.pvs, o.Claim.Spec.VolumeName)
		}
		if o.Volume != nil {
			if node, err := pinnedNode(o.Volume); err == nil {
				o.NodeName = node
				o.Node = findByName(w.nodes, node)
			}
		}
		obs.Ordinals = append(obs.Ordinals, o)
	}
	return obs
}

func findByName[T interface {
	comparable
	metav1.Object
}](objs []T, name string) T {
	var zero T
	for _, o := range objs {
		if o != zero && o.GetName() == name {
			return o
		}
	}
	return zero
}

func describe(d Decision) string {
	return fmt.Sprintf("%d:%s/%s%v", d.Ordinal, d.Action, d.Reason, d.Gates)
}
