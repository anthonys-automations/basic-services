package reconciler

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/config"
)

const (
	StorageClass  = "local-path"
	HostnameLabel = "kubernetes.io/hostname"
)

// Action is the outcome reported for a set or an ordinal.
type Action string

const (
	// Kept: nothing to do, the claim is healthy or not (yet) a candidate.
	Kept Action = "kept"
	// Refused: an invariant failed; the job cannot tell healthy from lost.
	Refused Action = "refused"
	// PendingDeletion: the claim is already terminating; an operator verifies.
	PendingDeletion Action = "pending_deletion"
	// Blocked: the node was replaced but a disruption gate stops replacement.
	Blocked Action = "blocked"
	// WouldReplace: dry-run report of a replacement every gate allows.
	WouldReplace Action = "would_replace"
	// Replace: live plan, executed after a fresh re-read. Logged only as
	// DeleteRequested or Blocked.
	Replace Action = "replace"
	// DeleteRequested: the API server accepted the conditional PVC delete.
	DeleteRequested Action = "delete_requested"
)

// Node-loss evidence.
const (
	NodeMissing   = "node_missing"
	NodeRecreated = "node_recreated"
	NodePresent   = "node_present"
)

// Evidence identifies the objects behind a decision. UIDs and creation
// timestamps never change for the same object, so equal evidence on a re-read
// means the decision is about the same objects.
type Evidence struct {
	Pod, PodUID       string
	Claim, ClaimUID   string
	Volume, VolumeUID string
	Node, NodeUID     string
	VolumeCreated     time.Time
	NodeCreated       time.Time
}

// Decision is the verdict for the set (Ordinal -1) or one ordinal.
type Decision struct {
	Ordinal  int
	Action   Action
	Reason   string
	Detail   string
	Gates    []string
	Evidence Evidence
	// Result is the live execution outcome; empty means the default for Action.
	Result string

	candidate   bool
	healthyPeer bool
}

// Plan is the pure result of Decide.
type Plan struct {
	SetUID    types.UID
	Replicas  int32
	Set       *Decision // non-nil when the set as a whole is not a target
	Decisions []Decision
	Target    int // index into Decisions of the live replacement, or -1
}

// Decide turns one observation into a plan without side effects.
func Decide(cfg config.Config, obs Observation) Plan {
	plan := Plan{Target: -1}
	if obs.Set != nil {
		plan.SetUID = obs.Set.UID
	}
	replicas, verdict := assessSet(cfg, obs.Set)
	plan.Replicas = replicas
	if verdict != nil {
		plan.Set = verdict
		return plan
	}
	if len(obs.Ordinals) != int(replicas) {
		plan.Set = &Decision{Ordinal: -1, Action: Refused, Reason: "observation_incomplete",
			Detail: fmt.Sprintf("observed %d of %d ordinals", len(obs.Ordinals), replicas)}
		return plan
	}

	var candidates []int
	for i, o := range obs.Ordinals {
		d := assessOrdinal(cfg, obs.Set, o)
		if d.Ordinal != i {
			d = Decision{Ordinal: o.Ordinal, Action: Refused, Reason: "observation_incomplete",
				Detail: fmt.Sprintf("ordinal %d observed at position %d", o.Ordinal, i)}
		}
		if d.candidate {
			candidates = append(candidates, i)
		}
		plan.Decisions = append(plan.Decisions, d)
	}

	for _, c := range candidates {
		d := &plan.Decisions[c]
		pod := obs.Ordinals[c].Pod
		switch {
		case pod == nil:
			d.Gates = append(d.Gates, "pod_absent")
		case pod.DeletionTimestamp != nil:
			d.Gates = append(d.Gates, "pod_terminating")
		case podReady(pod):
			d.Gates = append(d.Gates, "pod_ready")
		}
		if len(candidates) > 1 {
			d.Gates = append(d.Gates, "multiple_candidates")
		}
		if replicas == 1 {
			if !cfg.AllowSingleReplica {
				d.Gates = append(d.Gates, "single_replica_not_acknowledged")
			}
		} else {
			for p, peer := range plan.Decisions {
				if p != c && !peer.healthyPeer {
					d.Gates = append(d.Gates, "peer_unhealthy:"+strconv.Itoa(peer.Ordinal))
				}
			}
		}

		switch {
		case len(d.Gates) > 0:
			d.Action = Blocked
		case cfg.DryRun:
			d.Action = WouldReplace
		default:
			d.Action = Replace
			plan.Target = c
		}
	}
	return plan
}

// ExitCode is the pass result before any execution: 1 for anything an
// operator must resolve, 0 for no-ops and dry-run reports.
func (p Plan) ExitCode(dryRun bool) int {
	if p.Set != nil && p.Set.Action == Refused {
		return 1
	}
	for _, d := range p.Decisions {
		switch {
		case d.Action == Refused, d.Action == PendingDeletion:
			return 1
		case d.Action == Blocked && !dryRun:
			return 1
		}
	}
	return 0
}

// assessSet returns the desired replica count, or a verdict when the set is
// absent, not a recovery target, or has a shape v1 does not support.
func assessSet(cfg config.Config, set *appsv1.StatefulSet) (int32, *Decision) {
	verdict := func(a Action, reason, detail string) (int32, *Decision) {
		return 0, &Decision{Ordinal: -1, Action: a, Reason: reason, Detail: detail}
	}
	switch {
	case set == nil:
		return verdict(Kept, "statefulset_absent", "StatefulSet not found; nothing to do until it exists")
	case set.DeletionTimestamp != nil:
		return verdict(Kept, "statefulset_terminating", "a terminating StatefulSet is not a recovery target")
	case set.Spec.Replicas == nil:
		return verdict(Refused, "statefulset_replicas_unset", "spec.replicas is not set")
	case *set.Spec.Replicas < 0:
		return verdict(Refused, "statefulset_replicas_invalid", fmt.Sprintf("spec.replicas is %d", *set.Spec.Replicas))
	case *set.Spec.Replicas == 0:
		return verdict(Kept, "statefulset_zero_replicas", "no desired ordinals")
	case set.Spec.Ordinals != nil && set.Spec.Ordinals.Start != 0:
		return verdict(Refused, "statefulset_ordinals_not_zero_based", fmt.Sprintf("spec.ordinals.start is %d", set.Spec.Ordinals.Start))
	}
	templates := set.Spec.VolumeClaimTemplates
	if len(templates) != 1 || templates[0].Name != cfg.ClaimTemplate {
		names := make([]string, 0, len(templates))
		for _, t := range templates {
			names = append(names, t.Name)
		}
		return verdict(Refused, "claim_templates_unsupported",
			fmt.Sprintf("want exactly one claim template %q, found %v", cfg.ClaimTemplate, names))
	}
	spec := templates[0].Spec
	if class := ptrValue(spec.StorageClassName); class != StorageClass {
		return verdict(Refused, "claim_template_storage_class", fmt.Sprintf("template storage class is %q, want %q", class, StorageClass))
	}
	if !onlyReadWriteOnce(spec.AccessModes) {
		return verdict(Refused, "claim_template_access_modes", fmt.Sprintf("template access modes are %v, want [ReadWriteOnce]", spec.AccessModes))
	}
	return *set.Spec.Replicas, nil
}

// assessOrdinal checks every ownership and binding invariant before it looks
// at node-loss evidence, so a candidate is always a fully validated one.
func assessOrdinal(cfg config.Config, set *appsv1.StatefulSet, o OrdinalObservation) Decision {
	d := Decision{Ordinal: o.Ordinal, Evidence: Evidence{Pod: o.PodName, Claim: o.ClaimName}}
	verdict := func(a Action, reason, format string, args ...any) Decision {
		d.Action, d.Reason, d.Detail = a, reason, fmt.Sprintf(format, args...)
		return d
	}
	if o.PodName != podName(set.Name, o.Ordinal) || o.ClaimName != claimName(cfg.ClaimTemplate, o.PodName) {
		return verdict(Refused, "observation_incomplete", "ordinal %d observed as pod %q claim %q", o.Ordinal, o.PodName, o.ClaimName)
	}
	pod, claim, pv, node := o.Pod, o.Claim, o.Volume, o.Node
	if pod != nil {
		d.Evidence.PodUID = string(pod.UID)
	}

	if claim == nil {
		return verdict(Kept, "claim_absent", "claim not created yet")
	}
	d.Evidence.ClaimUID = string(claim.UID)
	d.Evidence.Volume = claim.Spec.VolumeName
	if pv != nil {
		d.Evidence.VolumeUID = string(pv.UID)
		d.Evidence.VolumeCreated = pv.CreationTimestamp.Time
	}
	if claim.DeletionTimestamp != nil {
		return verdict(PendingDeletion, "claim_terminating",
			"claim deletion was requested at %s and has not completed; verify the old binding and finish recovery by hand",
			claim.DeletionTimestamp.UTC().Format(time.RFC3339))
	}
	if class := ptrValue(claim.Spec.StorageClassName); class != StorageClass {
		return verdict(Refused, "claim_storage_class", "claim storage class is %q, want %q", class, StorageClass)
	}
	if !onlyReadWriteOnce(claim.Spec.AccessModes) {
		return verdict(Refused, "claim_access_modes", "claim access modes are %v, want [ReadWriteOnce]", claim.Spec.AccessModes)
	}
	if problem := claimOwnerConflict(set, o); problem != "" {
		return verdict(Refused, "claim_owner_conflict", "%s", problem)
	}
	switch {
	case claim.Status.Phase == corev1.ClaimLost:
		return verdict(Refused, "claim_lost", "claim phase is Lost")
	case claim.Status.Phase != corev1.ClaimBound:
		return verdict(Kept, "claim_unbound", "claim phase is %q; not yet bound", claim.Status.Phase)
	case claim.Spec.VolumeName == "":
		return verdict(Refused, "claim_binding_inconsistent", "claim is Bound but names no volume")
	}

	if pv == nil {
		return verdict(Refused, "pv_missing", "bound claim names volume %q, which does not exist", claim.Spec.VolumeName)
	}
	switch ref := pv.Spec.ClaimRef; {
	case pv.DeletionTimestamp != nil:
		return verdict(Refused, "pv_terminating", "volume is terminating")
	case pv.Status.Phase != corev1.VolumeBound:
		return verdict(Refused, "pv_not_bound", "volume phase is %q", pv.Status.Phase)
	case pv.Spec.StorageClassName != StorageClass:
		return verdict(Refused, "pv_storage_class", "volume storage class is %q, want %q", pv.Spec.StorageClassName, StorageClass)
	case pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete:
		return verdict(Refused, "pv_reclaim_policy", "volume reclaim policy is %q, want Delete", pv.Spec.PersistentVolumeReclaimPolicy)
	case pv.Spec.HostPath == nil && pv.Spec.Local == nil:
		return verdict(Refused, "pv_not_local", "volume is neither hostPath nor local")
	case ref == nil:
		return verdict(Refused, "pv_claim_ref_mismatch", "volume has no claimRef")
	case (ref.Kind != "" && ref.Kind != "PersistentVolumeClaim") || ref.Namespace != claim.Namespace || ref.Name != claim.Name || ref.UID != claim.UID:
		return verdict(Refused, "pv_claim_ref_mismatch", "volume claimRef is %s %s/%s uid %s, want claim %s/%s uid %s",
			ref.Kind, ref.Namespace, ref.Name, ref.UID, claim.Namespace, claim.Name, claim.UID)
	case pv.CreationTimestamp.IsZero():
		return verdict(Refused, "pv_creation_timestamp_missing", "volume has no creation timestamp")
	}
	nodeName, err := pinnedNode(pv)
	if err != nil {
		return verdict(Refused, "pv_node_affinity_unsupported", "%v", err)
	}
	d.Evidence.Node = nodeName
	if o.NodeName != nodeName {
		return verdict(Refused, "observation_incomplete", "node %q was not read", nodeName)
	}

	if pod != nil {
		if problem := podOwnershipProblem(cfg, set, o); problem != "" {
			return verdict(Refused, "pod_ownership_mismatch", "%s", problem)
		}
		if pod.Spec.NodeName != "" && pod.Spec.NodeName != nodeName {
			return verdict(Refused, "pod_node_mismatch", "pod is assigned to node %q but its volume is pinned to %q", pod.Spec.NodeName, nodeName)
		}
	}

	if node == nil {
		d.candidate = true
		return verdict(Blocked, NodeMissing, "node %q no longer exists", nodeName)
	}
	d.Evidence.NodeUID = string(node.UID)
	d.Evidence.NodeCreated = node.CreationTimestamp.Time
	if label, ok := node.Labels[HostnameLabel]; !ok || label != nodeName {
		return verdict(Refused, "node_hostname_label_mismatch", "node %q has %s=%q; this design requires them to be equal", nodeName, HostnameLabel, label)
	}
	if node.CreationTimestamp.IsZero() {
		return verdict(Refused, "node_creation_timestamp_missing", "node has no creation timestamp")
	}
	if node.CreationTimestamp.After(pv.CreationTimestamp.Time) {
		d.candidate = true
		return verdict(Blocked, NodeRecreated, "node %q was registered after the volume was created", nodeName)
	}
	d.healthyPeer = pod != nil && pod.DeletionTimestamp == nil && podReady(pod)
	return verdict(Kept, NodePresent, "node predates the volume")
}

// pinnedNode accepts exactly one required term with exactly one
// kubernetes.io/hostname In [<one value>] expression and nothing else.
func pinnedNode(pv *corev1.PersistentVolume) (string, error) {
	aff := pv.Spec.NodeAffinity
	if aff == nil || aff.Required == nil {
		return "", fmt.Errorf("volume has no required node affinity")
	}
	terms := aff.Required.NodeSelectorTerms
	if len(terms) != 1 {
		return "", fmt.Errorf("volume has %d node selector terms, want 1", len(terms))
	}
	if len(terms[0].MatchFields) != 0 || len(terms[0].MatchExpressions) != 1 {
		return "", fmt.Errorf("node selector term has %d expressions and %d field selectors, want 1 and 0",
			len(terms[0].MatchExpressions), len(terms[0].MatchFields))
	}
	e := terms[0].MatchExpressions[0]
	if e.Key != HostnameLabel || e.Operator != corev1.NodeSelectorOpIn || len(e.Values) != 1 || e.Values[0] == "" {
		return "", fmt.Errorf("node selector is %s %s %v, want %s In [<one node>]", e.Key, e.Operator, e.Values, HostnameLabel)
	}
	return e.Values[0], nil
}

// claimOwnerConflict allows no owner reference (the retention default), or the
// references the StatefulSet controller sets for a retention policy: this set,
// and the ordinal's current pod.
func claimOwnerConflict(set *appsv1.StatefulSet, o OrdinalObservation) string {
	for _, ref := range o.Claim.OwnerReferences {
		switch {
		case ref.APIVersion == "apps/v1" && ref.Kind == "StatefulSet" && ref.Name == set.Name && ref.UID == set.UID:
		case ref.APIVersion == "v1" && ref.Kind == "Pod" && ref.Name == o.PodName && (o.Pod == nil || ref.UID == o.Pod.UID):
		default:
			return fmt.Sprintf("claim is owned by %s %s %s uid %s", ref.APIVersion, ref.Kind, ref.Name, ref.UID)
		}
	}
	return ""
}

// podOwnershipProblem requires the pod to be controlled by this exact set and
// to mount the expected claim through the template's volume.
func podOwnershipProblem(cfg config.Config, set *appsv1.StatefulSet, o OrdinalObservation) string {
	ref := metav1.GetControllerOf(o.Pod)
	if ref == nil || ref.APIVersion != "apps/v1" || ref.Kind != "StatefulSet" || ref.Name != set.Name || ref.UID != set.UID {
		if ref == nil {
			return "pod has no controller"
		}
		return fmt.Sprintf("pod is controlled by %s %s %s uid %s, not this StatefulSet", ref.APIVersion, ref.Kind, ref.Name, ref.UID)
	}
	if claim := podClaim(cfg, o.Pod); claim != o.ClaimName {
		return fmt.Sprintf("pod volume %q references claim %q, want %q", cfg.ClaimTemplate, claim, o.ClaimName)
	}
	return ""
}

func podClaim(cfg config.Config, pod *corev1.Pod) string {
	for _, v := range pod.Spec.Volumes {
		if v.Name == cfg.ClaimTemplate && v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func onlyReadWriteOnce(modes []corev1.PersistentVolumeAccessMode) bool {
	return slices.Equal(modes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce})
}

func ptrValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// samePlan reports the first difference that would change what a live run
// does or which objects it does it to.
func samePlan(a, b Plan) string {
	switch {
	case a.SetUID != b.SetUID:
		return fmt.Sprintf("StatefulSet uid changed from %s to %s", a.SetUID, b.SetUID)
	case a.Replicas != b.Replicas:
		return fmt.Sprintf("replicas changed from %d to %d", a.Replicas, b.Replicas)
	case (a.Set == nil) != (b.Set == nil):
		return "StatefulSet verdict changed"
	case len(a.Decisions) != len(b.Decisions):
		return "ordinal count changed"
	case a.Target != b.Target:
		return fmt.Sprintf("replacement target changed from index %d to %d", a.Target, b.Target)
	}
	for i := range a.Decisions {
		x, y := a.Decisions[i], b.Decisions[i]
		switch {
		case x.Action != y.Action || x.Reason != y.Reason:
			return fmt.Sprintf("ordinal %d decision changed from %s/%s to %s/%s", x.Ordinal, x.Action, x.Reason, y.Action, y.Reason)
		case !slices.Equal(x.Gates, y.Gates):
			return fmt.Sprintf("ordinal %d gates changed from [%s] to [%s]", x.Ordinal, strings.Join(x.Gates, ","), strings.Join(y.Gates, ","))
		case !x.Evidence.equal(y.Evidence):
			return fmt.Sprintf("ordinal %d object identities changed", x.Ordinal)
		}
	}
	return ""
}

func (e Evidence) equal(o Evidence) bool {
	return e.Pod == o.Pod && e.PodUID == o.PodUID && e.Claim == o.Claim && e.ClaimUID == o.ClaimUID &&
		e.Volume == o.Volume && e.VolumeUID == o.VolumeUID && e.Node == o.Node && e.NodeUID == o.NodeUID &&
		e.VolumeCreated.Equal(o.VolumeCreated) && e.NodeCreated.Equal(o.NodeCreated)
}
