package reconciler

import (
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDecide(t *testing.T) {
	deleted := ptrTo(metav1.NewTime(pvCreated.Add(48 * time.Hour)))
	notReady := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	ready := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	kept2 := []string{"0:kept/node_present[]", "1:kept/node_present[]"}

	tests := []struct {
		name        string
		replicas    int
		live        bool
		allowSingle bool
		mutate      func(*world)
		wantSet     string
		want        []string
		wantExit    int
	}{
		{name: "healthy set", replicas: 2, want: kept2},
		{name: "healthy set live", replicas: 2, live: true, want: kept2},
		{name: "cordoned NotReady node with drained pod is kept", replicas: 2, live: true, mutate: func(w *world) {
			w.nodes[1].Spec.Unschedulable = true
			w.nodes[1].Status.Conditions[0].Status = corev1.ConditionUnknown
			w.pods[1] = nil
		}, want: kept2},
		{name: "node registered at the same instant as the PV is kept", replicas: 2, live: true, mutate: func(w *world) {
			w.nodes[1] = newNode("node-1", "other-node-uid", pvCreated)
			w.pods[1].Status.Conditions = notReady
		}, want: kept2},

		// Set-level outcomes.
		{name: "statefulset absent", replicas: 1, mutate: func(w *world) { w.set = nil }, wantSet: "kept/statefulset_absent"},
		{name: "zero replicas", replicas: 0, live: true, wantSet: "kept/statefulset_zero_replicas"},
		{name: "terminating statefulset", replicas: 2, live: true, mutate: func(w *world) {
			w.set.DeletionTimestamp = deleted
			w.loseNode(1, false)
		}, wantSet: "kept/statefulset_terminating"},
		{name: "replicas unset", replicas: 2, mutate: func(w *world) { w.set.Spec.Replicas = nil },
			wantSet: "refused/statefulset_replicas_unset", wantExit: 1},
		{name: "ordinals not zero based", replicas: 2, mutate: func(w *world) {
			w.set.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 1}
		}, wantSet: "refused/statefulset_ordinals_not_zero_based", wantExit: 1},
		{name: "extra claim template", replicas: 2, mutate: func(w *world) {
			extra := w.set.Spec.VolumeClaimTemplates[0]
			extra.Name = "wal"
			w.set.Spec.VolumeClaimTemplates = append(w.set.Spec.VolumeClaimTemplates, extra)
		}, wantSet: "refused/claim_templates_unsupported", wantExit: 1},
		{name: "template with another storage class", replicas: 2, mutate: func(w *world) {
			w.set.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = ptrTo("longhorn")
		}, wantSet: "refused/claim_template_storage_class", wantExit: 1},
		{name: "template with ReadWriteMany", replicas: 2, mutate: func(w *world) {
			w.set.Spec.VolumeClaimTemplates[0].Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
		}, wantSet: "refused/claim_template_access_modes", wantExit: 1},

		// Claims that are not candidates yet.
		{name: "new claim not created", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1] = nil
		}, want: []string{"0:kept/node_present[]", "1:kept/claim_absent[]"}},
		{name: "pending replacement claim", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].Spec.VolumeName = ""
			w.claims[1].Status.Phase = corev1.ClaimPending
		}, want: []string{"0:kept/node_present[]", "1:kept/claim_unbound[]"}},
		{name: "terminating claim in dry run", replicas: 2, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].DeletionTimestamp = deleted
		}, want: []string{"0:kept/node_present[]", "1:pending_deletion/claim_terminating[]"}, wantExit: 1},

		// Invalid or unsupported claims and volumes, even when the node is gone.
		{name: "lost claim", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].Status.Phase = corev1.ClaimLost
		}, want: []string{"0:kept/node_present[]", "1:refused/claim_lost[]"}, wantExit: 1},
		{name: "claim with another storage class", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].Spec.StorageClassName = ptrTo("longhorn")
		}, want: []string{"0:kept/node_present[]", "1:refused/claim_storage_class[]"}, wantExit: 1},
		{name: "claim owned by something else", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: testSet, UID: "old-set-uid"}}
		}, want: []string{"0:kept/node_present[]", "1:refused/claim_owner_conflict[]"}, wantExit: 1},
		{name: "claim owned by this set and its pod under a retention policy", replicas: 2, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].OwnerReferences = []metav1.OwnerReference{
				{APIVersion: "apps/v1", Kind: "StatefulSet", Name: testSet, UID: w.set.UID},
				{APIVersion: "v1", Kind: "Pod", Name: w.pods[1].Name, UID: w.pods[1].UID},
			}
		}, want: []string{"0:kept/node_present[]", "1:would_replace/node_missing[]"}},
		{name: "missing PV", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1] = nil
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_missing[]"}, wantExit: 1},
		{name: "terminating PV", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].DeletionTimestamp = deleted
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_terminating[]"}, wantExit: 1},
		{name: "released PV", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Status.Phase = corev1.VolumeReleased
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_not_bound[]"}, wantExit: 1},
		{name: "PV with another storage class", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.StorageClassName = "local-path-retain"
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_storage_class[]"}, wantExit: 1},
		{name: "PV with Retain policy", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_reclaim_policy[]"}, wantExit: 1},
		{name: "network PV", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.PersistentVolumeSource = corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "nfs", Path: "/x"}}
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_not_local[]"}, wantExit: 1},
		{name: "local PV source is supported", replicas: 2, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.PersistentVolumeSource = corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/disk"}}
		}, want: []string{"0:kept/node_present[]", "1:would_replace/node_missing[]"}},
		{name: "PV bound to another claim UID", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.ClaimRef.UID = "previous-claim-uid"
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_claim_ref_mismatch[]"}, wantExit: 1},
		{name: "PV bound to a claim in another namespace", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.ClaimRef.Namespace = "other"
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_claim_ref_mismatch[]"}, wantExit: 1},
		{name: "PV without claimRef", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.ClaimRef = nil
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_claim_ref_mismatch[]"}, wantExit: 1},
		{name: "PV without creation timestamp", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, true)
			w.pvs[1].CreationTimestamp = metav1.Time{}
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_creation_timestamp_missing[]"}, wantExit: 1},

		// Node affinity must name exactly one node.
		{name: "missing node affinity", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.NodeAffinity = nil
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_node_affinity_unsupported[]"}, wantExit: 1},
		{name: "multiple node selector terms", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			terms := &w.pvs[1].Spec.NodeAffinity.Required.NodeSelectorTerms
			*terms = append(*terms, (*terms)[0])
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_node_affinity_unsupported[]"}, wantExit: 1},
		{name: "extra node selector expression", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			exprs := &w.pvs[1].Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions
			*exprs = append(*exprs, corev1.NodeSelectorRequirement{Key: "disk", Operator: corev1.NodeSelectorOpExists})
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_node_affinity_unsupported[]"}, wantExit: 1},
		{name: "wrong affinity key", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Key = "topology.kubernetes.io/zone"
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_node_affinity_unsupported[]"}, wantExit: 1},
		{name: "two affinity values", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			e := &w.pvs[1].Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0]
			e.Values = append(e.Values, "node-9")
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_node_affinity_unsupported[]"}, wantExit: 1},
		{name: "NotIn affinity", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[1].Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Operator = corev1.NodeSelectorOpNotIn
		}, want: []string{"0:kept/node_present[]", "1:refused/pv_node_affinity_unsupported[]"}, wantExit: 1},

		// Node evidence.
		{name: "hostname label differs from node name", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, true)
			w.nodes[1].Labels[HostnameLabel] = "node-1.example"
		}, want: []string{"0:kept/node_present[]", "1:refused/node_hostname_label_mismatch[]"}, wantExit: 1},
		{name: "node without creation timestamp", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, true)
			w.nodes[1].CreationTimestamp = metav1.Time{}
		}, want: []string{"0:kept/node_present[]", "1:refused/node_creation_timestamp_missing[]"}, wantExit: 1},

		// Pod identity.
		{name: "unrelated pod with the expected name", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pods[1].OwnerReferences[0].UID = "old-set-uid"
		}, want: []string{"0:kept/node_present[]", "1:refused/pod_ownership_mismatch[]"}, wantExit: 1},
		{name: "pod without controller", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pods[1].OwnerReferences = nil
		}, want: []string{"0:kept/node_present[]", "1:refused/pod_ownership_mismatch[]"}, wantExit: 1},
		{name: "pod mounting another claim", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pods[1].Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "data-other"
		}, want: []string{"0:kept/node_present[]", "1:refused/pod_ownership_mismatch[]"}, wantExit: 1},
		{name: "pod assigned to another node", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, true)
			w.pods[1].Spec.NodeName = "node-0"
		}, want: []string{"0:kept/node_present[]", "1:refused/pod_node_mismatch[]"}, wantExit: 1},

		// Candidates.
		{name: "missing node in dry run", replicas: 2, mutate: func(w *world) { w.loseNode(1, false) },
			want: []string{"0:kept/node_present[]", "1:would_replace/node_missing[]"}},
		{name: "recreated node in dry run", replicas: 2, mutate: func(w *world) { w.loseNode(1, true) },
			want: []string{"0:kept/node_present[]", "1:would_replace/node_recreated[]"}},
		{name: "recreated node with the old pod still bound", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, true)
			w.pods[1].Spec.NodeName = "node-1"
			w.pods[1].Status.Conditions = notReady
		}, want: []string{"0:kept/node_present[]", "1:replace/node_recreated[]"}},
		{name: "missing node in live mode", replicas: 2, live: true, mutate: func(w *world) { w.loseNode(1, false) },
			want: []string{"0:kept/node_present[]", "1:replace/node_missing[]"}},

		// Disruption gates.
		{name: "ready target", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, true)
			w.pods[1].Status.Conditions = ready
		}, want: []string{"0:kept/node_present[]", "1:blocked/node_recreated[pod_ready]"}, wantExit: 1},
		{name: "ready target in dry run", replicas: 2, mutate: func(w *world) {
			w.loseNode(1, true)
			w.pods[1].Status.Conditions = ready
		}, want: []string{"0:kept/node_present[]", "1:blocked/node_recreated[pod_ready]"}},
		{name: "absent target pod", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pods[1] = nil
		}, want: []string{"0:kept/node_present[]", "1:blocked/node_missing[pod_absent]"}, wantExit: 1},
		{name: "terminating target pod", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pods[1].DeletionTimestamp = deleted
		}, want: []string{"0:kept/node_present[]", "1:blocked/node_missing[pod_terminating]"}, wantExit: 1},
		{name: "two candidates", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(0, false)
			w.loseNode(1, true)
		}, want: []string{
			"0:blocked/node_missing[multiple_candidates peer_unhealthy:1]",
			"1:blocked/node_recreated[multiple_candidates peer_unhealthy:0]",
		}, wantExit: 1},
		{name: "unready peer", replicas: 3, live: true, mutate: func(w *world) {
			w.loseNode(2, false)
			w.pods[0].Status.Conditions = notReady
		}, want: []string{"0:kept/node_present[]", "1:kept/node_present[]", "2:blocked/node_missing[peer_unhealthy:0]"}, wantExit: 1},
		{name: "terminating peer pod", replicas: 3, live: true, mutate: func(w *world) {
			w.loseNode(2, false)
			w.pods[1].DeletionTimestamp = deleted
		}, want: []string{"0:kept/node_present[]", "1:kept/node_present[]", "2:blocked/node_missing[peer_unhealthy:1]"}, wantExit: 1},
		{name: "peer still recovering its claim", replicas: 3, live: true, mutate: func(w *world) {
			w.loseNode(2, false)
			w.claims[0].Status.Phase = corev1.ClaimPending
			w.claims[0].Spec.VolumeName = ""
		}, want: []string{"0:kept/claim_unbound[]", "1:kept/node_present[]", "2:blocked/node_missing[peer_unhealthy:0]"}, wantExit: 1},
		{name: "peer with refused claim", replicas: 2, live: true, mutate: func(w *world) {
			w.loseNode(1, false)
			w.pvs[0].Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		}, want: []string{"0:refused/pv_reclaim_policy[]", "1:blocked/node_missing[peer_unhealthy:0]"}, wantExit: 1},
		{name: "single replica without acknowledgement in live mode", replicas: 1, live: true, mutate: func(w *world) { w.loseNode(0, false) },
			want: []string{"0:blocked/node_missing[single_replica_not_acknowledged]"}, wantExit: 1},
		{name: "single replica without acknowledgement in dry run", replicas: 1, mutate: func(w *world) { w.loseNode(0, false) },
			want: []string{"0:blocked/node_missing[single_replica_not_acknowledged]"}},
		{name: "acknowledged single replica in dry run", replicas: 1, allowSingle: true, mutate: func(w *world) { w.loseNode(0, false) },
			want: []string{"0:would_replace/node_missing[]"}},
		{name: "acknowledged single replica in live mode", replicas: 1, live: true, allowSingle: true, mutate: func(w *world) { w.loseNode(0, false) },
			want: []string{"0:replace/node_missing[]"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(tc.replicas)
			if tc.mutate != nil {
				tc.mutate(w)
			}
			cfg := testConfig(!tc.live, tc.allowSingle)
			plan := Decide(cfg, w.observation(cfg))

			gotSet := ""
			if plan.Set != nil {
				gotSet = string(plan.Set.Action) + "/" + plan.Set.Reason
			}
			var got []string
			for _, d := range plan.Decisions {
				got = append(got, describe(d))
			}
			if gotSet != tc.wantSet || !slices.Equal(got, tc.want) {
				t.Fatalf("decisions:\n got set=%q %q\nwant set=%q %q", gotSet, got, tc.wantSet, tc.want)
			}
			wantTarget := slices.IndexFunc(tc.want, func(s string) bool { return strings.Contains(s, ":replace/") })
			if plan.Target != wantTarget {
				t.Errorf("target = %d, want %d", plan.Target, wantTarget)
			}
			if code := plan.ExitCode(cfg.DryRun); code != tc.wantExit {
				t.Errorf("exit code = %d, want %d", code, tc.wantExit)
			}
			// Decide is pure: the same observation always yields the same plan.
			if diff := samePlan(plan, Decide(cfg, w.observation(cfg))); diff != "" {
				t.Errorf("repeated Decide differs: %s", diff)
			}
		})
	}
}

func TestDecideRejectsIncompleteObservation(t *testing.T) {
	w := newWorld(2)
	cfg := testConfig(false, false)
	obs := w.observation(cfg)
	obs.Ordinals = obs.Ordinals[:1]
	plan := Decide(cfg, obs)
	if plan.Set == nil || plan.Set.Action != Refused || plan.Set.Reason != "observation_incomplete" || plan.ExitCode(false) != 1 {
		t.Fatalf("plan for truncated observation = %+v", plan.Set)
	}
}
