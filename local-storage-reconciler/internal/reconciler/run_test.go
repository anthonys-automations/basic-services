package reconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/config"
)

var (
	pvcResource = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	podResource = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	pvResource  = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}

	claim1     = claimName("data", podName(testSet, 1))
	pod1       = podName(testSet, 1)
	deletePVC1 = "delete persistentvolumeclaims " + claim1
	deletePod1 = "delete pods " + pod1
)

// newFakeAPI serves w. Unlike the plain fake it enforces delete
// preconditions and graceful deletion: a deleted PVC (held by pvc-protection)
// or pod stays visible with a deletion timestamp until a test removes it.
func newFakeAPI(t *testing.T, w *world) *fake.Clientset {
	t.Helper()
	cs := fake.NewClientset(w.objects()...)
	cs.PrependReactor("delete", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		da := action.(clienttesting.DeleteAction)
		gvr := da.GetResource()
		p := da.GetDeleteOptions().Preconditions
		if p == nil || p.UID == nil || p.ResourceVersion == nil {
			t.Errorf("unconditional delete of %s %s", gvr.Resource, da.GetName())
			return true, nil, apierrors.NewBadRequest("test requires preconditions")
		}
		obj, err := cs.Tracker().Get(gvr, da.GetNamespace(), da.GetName())
		if err != nil {
			return true, nil, err
		}
		m, _ := meta.Accessor(obj)
		if *p.UID != m.GetUID() || *p.ResourceVersion != m.GetResourceVersion() {
			return true, nil, apierrors.NewConflict(gvr.GroupResource(), da.GetName(),
				fmt.Errorf("precondition failed: uid %s rv %s, object has uid %s rv %s", *p.UID, *p.ResourceVersion, m.GetUID(), m.GetResourceVersion()))
		}
		if m.GetDeletionTimestamp() == nil {
			m.SetDeletionTimestamp(ptrTo(metav1.NewTime(pvCreated.Add(72 * time.Hour))))
			m.SetResourceVersion(m.GetResourceVersion() + "1")
		}
		return true, nil, cs.Tracker().Update(gvr, obj, da.GetNamespace())
	})
	return cs
}

// react answers the nth (1-based; 0 = every) request of verb on the named
// object with fn, leaving other requests to the remaining reactors.
func react(cs *fake.Clientset, verb, resource, name string, nth int, fn func() (runtime.Object, error)) {
	seen := 0
	cs.PrependReactor(verb, resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(interface{ GetName() string }).GetName() != name {
			return false, nil, nil
		}
		seen++
		if nth != 0 && seen != nth {
			return false, nil, nil
		}
		obj, err := fn()
		return true, obj, err
	})
}

func fail(err error) func() (runtime.Object, error) {
	return func() (runtime.Object, error) { return nil, err }
}

func returns(obj runtime.Object) func() (runtime.Object, error) {
	return func() (runtime.Object, error) { return obj, nil }
}

type testRun struct {
	code    int
	records []map[string]any
	logs    string
}

func runPass(t *testing.T, ctx context.Context, cs *fake.Clientset, cfg config.Config) testRun {
	t.Helper()
	var buf bytes.Buffer
	r := New(cs, cfg, slog.New(slog.NewJSONHandler(&buf, nil)), func() time.Time { return pvCreated }, "test-commit")
	code := r.Run(ctx)
	run := testRun{code: code, logs: buf.String()}
	for line := range strings.Lines(buf.String()) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		run.records = append(run.records, rec)
	}
	if s := run.find("summary", -2); s == nil || s["exit_code"] != float64(code) || s["git_commit"] != "test-commit" {
		t.Errorf("summary = %v, want exit_code %d", s, code)
	}
	return run
}

// find returns the last record of event, for ordinal (-1 = set level, -2 = any).
func (r testRun) find(event string, ordinal int) map[string]any {
	for _, rec := range slices.Backward(r.records) {
		if rec["event"] != event {
			continue
		}
		o, has := rec["ordinal"]
		if ordinal == -2 || (ordinal == -1 && !has) || o == float64(ordinal) {
			return rec
		}
	}
	return nil
}

// requests lists every API request as "verb resource name" and fails on any
// verb other than a GET or DELETE by exact name.
func requests(t *testing.T, cs *fake.Clientset) []string {
	t.Helper()
	var out []string
	for _, a := range cs.Actions() {
		named, ok := a.(interface{ GetName() string })
		if (a.GetVerb() != "get" && a.GetVerb() != "delete") || !ok || named.GetName() == "" {
			t.Errorf("unexpected request %s %s", a.GetVerb(), a.GetResource().Resource)
			continue
		}
		out = append(out, a.GetVerb()+" "+a.GetResource().Resource+" "+named.GetName())
	}
	return out
}

func deletes(t *testing.T, cs *fake.Clientset) []string {
	t.Helper()
	return slices.DeleteFunc(requests(t, cs), func(r string) bool { return !strings.HasPrefix(r, "delete ") })
}

func observeRequests(replicas int) []string {
	out := []string{"get statefulsets " + testSet}
	for i := range replicas {
		pod := podName(testSet, i)
		out = append(out, "get persistentvolumeclaims "+claimName("data", pod), "get pods "+pod,
			"get persistentvolumes pv-"+strconv.Itoa(i), "get nodes node-"+strconv.Itoa(i))
	}
	return out
}

func checkFields(t *testing.T, rec map[string]any, want map[string]any) {
	t.Helper()
	if rec == nil {
		t.Fatalf("missing record, want %v", want)
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v (record %v)", k, rec[k], v, rec)
		}
	}
}

func TestRunDryRunNeverWrites(t *testing.T) {
	tests := []struct {
		name        string
		replicas    int
		allowSingle bool
		mutate      func(*world)
		wantCode    int
		wantAction  string // last ordinal, or the set when replicas is 0
		wantLevel   string
	}{
		{name: "healthy set", replicas: 2, wantAction: "kept", wantLevel: "INFO"},
		{name: "missing statefulset", replicas: 2, mutate: func(w *world) { w.set = nil }, wantAction: "kept", wantLevel: "INFO"},
		{name: "missing node", replicas: 2, mutate: func(w *world) { w.loseNode(1, false) }, wantAction: "would_replace", wantLevel: "WARN"},
		{name: "recreated node", replicas: 2, mutate: func(w *world) { w.loseNode(1, true) }, wantAction: "would_replace", wantLevel: "WARN"},
		{name: "single replica without acknowledgement", replicas: 1, mutate: func(w *world) { w.loseNode(0, false) }, wantAction: "blocked", wantLevel: "WARN"},
		{name: "acknowledged single replica", replicas: 1, allowSingle: true, mutate: func(w *world) { w.loseNode(0, false) }, wantAction: "would_replace", wantLevel: "WARN"},
		{name: "terminating claim", replicas: 2, mutate: func(w *world) {
			w.loseNode(1, false)
			w.claims[1].DeletionTimestamp = ptrTo(metav1.NewTime(nodeAfter))
		}, wantCode: 1, wantAction: "pending_deletion", wantLevel: "ERROR"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(tc.replicas)
			if tc.mutate != nil {
				tc.mutate(w)
			}
			cs := newFakeAPI(t, w)
			for range 2 {
				cs.ClearActions()
				got := runPass(t, context.Background(), cs, testConfig(true, tc.allowSingle))
				if got.code != tc.wantCode {
					t.Fatalf("exit code = %d, want %d\n%s", got.code, tc.wantCode, got.logs)
				}
				if writes := deletes(t, cs); len(writes) != 0 {
					t.Fatalf("dry run sent %v", writes)
				}
				ordinal := tc.replicas - 1
				if w.set == nil {
					ordinal = -1
				} else if !slices.Equal(requests(t, cs), observeRequests(tc.replicas)) {
					t.Errorf("requests = %v, want one observation", requests(t, cs))
				}
				checkFields(t, got.find("decision", ordinal), map[string]any{
					"action": tc.wantAction, "level": tc.wantLevel, "dry_run": true, "namespace": testNS, "statefulset": testSet})
			}
		})
	}
}

func TestRunLiveReplacesClaimThenPodOnce(t *testing.T) {
	w := newWorld(2)
	w.loseNode(1, false)
	cs := newFakeAPI(t, w)
	cfg := testConfig(false, false)
	ctx := context.Background()

	got := runPass(t, ctx, cs, cfg)
	if got.code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", got.code, got.logs)
	}
	want := slices.Concat(observeRequests(2), observeRequests(2), []string{deletePVC1, "get pods " + pod1, deletePod1})
	if reqs := requests(t, cs); !slices.Equal(reqs, want) {
		t.Fatalf("requests:\n got %q\nwant %q", reqs, want)
	}
	var opts []metav1.DeleteOptions
	for _, a := range cs.Actions() {
		if d, ok := a.(clienttesting.DeleteAction); ok {
			opts = append(opts, d.GetDeleteOptions())
		}
	}
	for i, want := range [][2]string{{"claim-uid-1", "11"}, {"pending-pod-uid-1", "17"}} {
		o := opts[i]
		if string(*o.Preconditions.UID) != want[0] || *o.Preconditions.ResourceVersion != want[1] {
			t.Errorf("delete %d preconditions = %s/%s, want %s/%s", i, *o.Preconditions.UID, *o.Preconditions.ResourceVersion, want[0], want[1])
		}
		if o.GracePeriodSeconds != nil || o.PropagationPolicy != nil || len(o.DryRun) != 0 {
			t.Errorf("delete %d options = %+v, want default graceful deletion", i, o)
		}
	}
	checkFields(t, got.find("decision", 1), map[string]any{
		"action": "delete_requested", "reason": "node_missing", "result": "pvc_and_pod_delete_accepted", "level": "WARN",
		"pvc": claim1, "pvc_uid": "claim-uid-1", "pv": "pv-1", "pv_uid": "uid-pv-1", "pod_uid": "pending-pod-uid-1",
		"node": "node-1", "node_uid": "", "dry_run": false, "pv_created": "2026-03-01T12:00:00Z"})
	checkFields(t, got.find("decision", 0), map[string]any{"action": "kept", "reason": "node_present"})
	if strings.Contains(got.logs, "/var/lib/rancher") {
		t.Errorf("logs contain object bodies:\n%s", got.logs)
	}

	// The claim waits behind pvc-protection for the terminating pod: a later
	// pass reports it and sends nothing.
	cs.ClearActions()
	again := runPass(t, ctx, cs, cfg)
	if again.code != 1 || len(deletes(t, cs)) != 0 {
		t.Fatalf("interrupted pass: exit %d, deletes %v", again.code, deletes(t, cs))
	}
	checkFields(t, again.find("decision", 1), map[string]any{
		"action": "pending_deletion", "reason": "claim_terminating", "pvc_uid": "claim-uid-1", "level": "ERROR"})

	// The controller and provisioner recreate both on a surviving node; the
	// replacement is never a target, while pending or once healthy.
	for _, err := range []error{
		cs.Tracker().Delete(pvcResource, testNS, claim1),
		cs.Tracker().Delete(podResource, testNS, pod1),
		cs.Tracker().Add(newPod(w.set, 1, "pod-uid-1b", "")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	replacement := newClaim(1, "claim-uid-1b", "")
	replacement.Status.Phase = corev1.ClaimPending
	if err := cs.Tracker().Add(replacement); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if r := runPass(t, ctx, cs, cfg); r.code != 0 || r.find("decision", 1)["reason"] != "claim_unbound" {
		t.Fatalf("pending replacement: exit %d\n%s", r.code, r.logs)
	}

	bound := newClaim(1, "claim-uid-1b", "pv-1b")
	newPV := newVolume(bound, "node-0", nodeAfter)
	healthyPod := newPod(w.set, 1, "pod-uid-1b", "node-0")
	for _, err := range []error{
		cs.Tracker().Update(pvcResource, bound, testNS),
		cs.Tracker().Add(newPV),
		cs.Tracker().Update(podResource, healthyPod, testNS),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		r := runPass(t, ctx, cs, cfg)
		if r.code != 0 {
			t.Fatalf("recovered set: exit %d\n%s", r.code, r.logs)
		}
		checkFields(t, r.find("decision", 1), map[string]any{"action": "kept", "reason": "node_present", "pvc_uid": "claim-uid-1b"})
	}
	if writes := deletes(t, cs); len(writes) != 0 {
		t.Fatalf("replacement resources deleted: %v", writes)
	}
}

func TestRunLiveFailsClosed(t *testing.T) {
	gr := func(resource string) schema.GroupResource { return schema.GroupResource{Resource: resource} }
	faults := []struct {
		class string
		err   func(resource, name string) error
	}{
		{"forbidden", func(r, n string) error { return apierrors.NewForbidden(gr(r), n, errors.New("RBAC")) }},
		{"unauthorized", func(r, n string) error { return apierrors.NewUnauthorized("token expired") }},
		{"throttled", func(r, n string) error { return apierrors.NewTooManyRequests("slow down", 1) }},
		{"server_error", func(r, n string) error { return apierrors.NewInternalError(errors.New("etcd")) }},
		{"server_error", func(r, n string) error { return apierrors.NewServiceUnavailable("starting") }},
		{"timeout", func(r, n string) error { return apierrors.NewServerTimeout(gr(r), "get", 1) }},
		{"timeout", func(r, n string) error { return fmt.Errorf("request: %w", context.DeadlineExceeded) }},
		{"transport", func(r, n string) error { return errors.New("dial tcp 10.43.0.1:443: connect: connection refused") }},
		{"not_found", func(r, n string) error { return apierrors.NewNotFound(gr(r), "some-other-name") }},
		{"unexpected_response", func(r, n string) error {
			return apierrors.NewGenericServerResponse(404, "get", gr(r), n, "404 page not found", 0, true)
		}},
	}
	targets := []struct{ resource, name string }{
		{"statefulsets", testSet}, {"persistentvolumeclaims", claim1}, {"pods", pod1}, {"persistentvolumes", "pv-1"}, {"nodes", "node-1"},
	}

	type check struct {
		code    int
		deletes []string
		reason  string // decision reason for ordinal 1; empty: no ordinal decision is logged
		result  string
		class   string // api_failure class, if one is expected
	}
	type liveCase struct {
		name  string
		setup func(*fake.Clientset, *world)
		want  check
	}
	var tests []liveCase
	for _, target := range targets {
		for _, f := range faults {
			err := f.err(target.resource, target.name)
			tests = append(tests,
				liveCase{name: "first read of " + target.resource + " " + f.class + " " + err.Error(),
					setup: func(cs *fake.Clientset, _ *world) { react(cs, "get", target.resource, target.name, 1, fail(err)) },
					want:  check{code: 1, class: f.class}},
				liveCase{name: "recheck of " + target.resource + " " + f.class + " " + err.Error(),
					setup: func(cs *fake.Clientset, _ *world) { react(cs, "get", target.resource, target.name, 2, fail(err)) },
					want:  check{code: 1, reason: "recheck_failed", result: "aborted", class: f.class}})
		}
	}
	changed := check{code: 1, reason: "recheck_changed", result: "aborted"}
	tests = append(tests, []liveCase{
		{name: "malformed response names another object", setup: func(cs *fake.Clientset, w *world) {
			other := w.pods[0].DeepCopy()
			react(cs, "get", "pods", pod1, 1, returns(other))
		}, want: check{code: 1, class: "malformed_response"}},
		{name: "node returns before the final check", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "get", "nodes", "node-1", 2, returns(newNode("node-1", "node-uid-1", nodeBefore)))
		}, want: changed},
		{name: "pod uid changes before the final check", setup: func(cs *fake.Clientset, w *world) {
			p := w.pods[1].DeepCopy()
			p.UID = "another-pod-uid"
			react(cs, "get", "pods", pod1, 2, returns(p))
		}, want: changed},
		{name: "claim recreated before the final check", setup: func(cs *fake.Clientset, w *world) {
			c := w.claims[1].DeepCopy()
			c.UID = "another-claim-uid"
			react(cs, "get", "persistentvolumeclaims", claim1, 2, returns(c))
		}, want: check{code: 1, reason: "recheck_changed", result: "aborted"}},
		{name: "set scaled before the final check", setup: func(cs *fake.Clientset, w *world) {
			s := w.set.DeepCopy()
			s.Spec.Replicas = ptrTo(int32(3))
			react(cs, "get", "statefulsets", testSet, 2, returns(s))
		}, want: changed},
		{name: "set recreated before the final check", setup: func(cs *fake.Clientset, w *world) {
			s := w.set.DeepCopy()
			s.UID = "new-set-uid"
			react(cs, "get", "statefulsets", testSet, 2, returns(s))
		}, want: changed},
		{name: "peer becomes unready before the final check", setup: func(cs *fake.Clientset, w *world) {
			p := w.pods[0].DeepCopy()
			p.Status.Conditions[0].Status = corev1.ConditionFalse
			react(cs, "get", "pods", podName(testSet, 0), 2, returns(p))
		}, want: changed},
		{name: "stale resourceVersion at delete", setup: func(cs *fake.Clientset, w *world) {
			cs.PrependReactor("delete", "persistentvolumeclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
				c := w.claims[1].DeepCopy()
				c.ResourceVersion = "12"
				return false, nil, cs.Tracker().Update(pvcResource, c, testNS)
			})
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "pvc_delete_failed", result: "rejected"}},
		{name: "claim delete forbidden", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "delete", "persistentvolumeclaims", claim1, 0, fail(apierrors.NewForbidden(pvcResource.GroupResource(), claim1, errors.New("RBAC"))))
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "pvc_delete_failed", result: "rejected"}},
		{name: "claim delete server error", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "delete", "persistentvolumeclaims", claim1, 0, fail(apierrors.NewInternalError(errors.New("etcd"))))
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "pvc_delete_failed", result: "uncertain"}},
		{name: "claim delete times out", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "delete", "persistentvolumeclaims", claim1, 0, fail(context.DeadlineExceeded))
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "pvc_delete_failed", result: "uncertain"}},
		{name: "pod delete fails after the claim delete", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "delete", "pods", pod1, 0, fail(apierrors.NewInternalError(errors.New("etcd"))))
		}, want: check{code: 1, deletes: []string{deletePVC1, deletePod1}, reason: "node_missing", result: "pod_delete_failed"}},
		{name: "pod lookup fails after the claim delete", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "get", "pods", pod1, 3, fail(apierrors.NewInternalError(errors.New("etcd"))))
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "node_missing", result: "pod_lookup_failed", class: "server_error"}},
		{name: "pod gone after the claim delete", setup: func(cs *fake.Clientset, w *world) {
			react(cs, "get", "pods", pod1, 3, fail(apierrors.NewNotFound(podResource.GroupResource(), pod1)))
		}, want: check{code: 0, deletes: []string{deletePVC1}, reason: "node_missing", result: "pod_already_gone"}},
		{name: "pod replaced after the claim delete", setup: func(cs *fake.Clientset, w *world) {
			p := w.pods[1].DeepCopy()
			p.UID = "replacement-pod-uid"
			react(cs, "get", "pods", pod1, 3, returns(p))
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "node_missing", result: "pod_replaced_not_deleted"}},
		{name: "pod already terminating after the claim delete", setup: func(cs *fake.Clientset, w *world) {
			p := w.pods[1].DeepCopy()
			p.DeletionTimestamp = ptrTo(metav1.NewTime(nodeAfter))
			react(cs, "get", "pods", pod1, 3, returns(p))
		}, want: check{code: 0, deletes: []string{deletePVC1}, reason: "node_missing", result: "pod_already_terminating"}},
		{name: "pod changed claim after the claim delete", setup: func(cs *fake.Clientset, w *world) {
			p := w.pods[1].DeepCopy()
			p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "data-elsewhere"
			react(cs, "get", "pods", pod1, 3, returns(p))
		}, want: check{code: 1, deletes: []string{deletePVC1}, reason: "node_missing", result: "pod_changed_not_deleted"}},
		{name: "pod resourceVersion moves before its delete", setup: func(cs *fake.Clientset, w *world) {
			cs.PrependReactor("delete", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				p := w.pods[1].DeepCopy()
				p.ResourceVersion = "18"
				return false, nil, cs.Tracker().Update(podResource, p, testNS)
			})
		}, want: check{code: 1, deletes: []string{deletePVC1, deletePod1}, reason: "node_missing", result: "pod_delete_failed"}},
	}...)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(2)
			w.loseNode(1, false)
			cs := newFakeAPI(t, w)
			tc.setup(cs, w)
			got := runPass(t, context.Background(), cs, testConfig(false, false))
			if got.code != tc.want.code {
				t.Fatalf("exit code = %d, want %d\n%s", got.code, tc.want.code, got.logs)
			}
			if d := deletes(t, cs); !slices.Equal(d, tc.want.deletes) {
				t.Fatalf("deletes = %q, want %q", d, tc.want.deletes)
			}
			d := got.find("decision", 1)
			if tc.want.reason == "" {
				if d != nil {
					t.Errorf("unexpected decision %v", d)
				}
			} else {
				checkFields(t, d, map[string]any{"reason": tc.want.reason, "result": tc.want.result})
			}
			if tc.want.class != "" {
				checkFields(t, got.find("api_failure", -2), map[string]any{"class": tc.want.class, "level": "ERROR"})
			}
		})
	}
}

func TestRunCancelled(t *testing.T) {
	t.Run("before the pass", func(t *testing.T) {
		w := newWorld(2)
		w.loseNode(1, false)
		cs := newFakeAPI(t, w)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := runPass(t, ctx, cs, testConfig(false, false))
		if got.code != 1 || len(cs.Actions()) != 0 {
			t.Fatalf("exit %d after %d requests", got.code, len(cs.Actions()))
		}
		checkFields(t, got.find("api_failure", -2), map[string]any{"class": "canceled"})
	})
	t.Run("between the final check and the claim delete", func(t *testing.T) {
		w := newWorld(2)
		w.loseNode(1, false)
		cs := newFakeAPI(t, w)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		react(cs, "get", "nodes", "node-1", 2, func() (runtime.Object, error) {
			cancel()
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "node-1")
		})
		got := runPass(t, ctx, cs, testConfig(false, false))
		if got.code != 1 || len(deletes(t, cs)) != 0 {
			t.Fatalf("exit %d, deletes %v", got.code, deletes(t, cs))
		}
		checkFields(t, got.find("decision", 1), map[string]any{"reason": "pvc_delete_failed", "result": "rejected"})
		if !strings.Contains(got.logs, `"result":"not_sent"`) {
			t.Errorf("delete not reported as not sent:\n%s", got.logs)
		}
	})
}

// TestConcurrentStaleRun models a second pass that observed the world before
// another pass replaced the claim: its re-read must stop it.
func TestConcurrentStaleRun(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run("recovered="+strconv.FormatBool(recovered), func(t *testing.T) {
			w := newWorld(2)
			w.loseNode(1, false)
			cs := newFakeAPI(t, w)
			cfg := testConfig(false, false)
			ctx := context.Background()

			var buf bytes.Buffer
			stale := New(cs, cfg, slog.New(slog.NewJSONHandler(&buf, nil)), func() time.Time { return pvCreated }, "stale")
			obs, err := stale.observe(ctx)
			if err != nil {
				t.Fatal(err)
			}
			plan := Decide(cfg, obs)
			if plan.Target != 1 {
				t.Fatalf("stale plan target = %d", plan.Target)
			}

			if got := runPass(t, ctx, cs, cfg); got.code != 0 {
				t.Fatalf("first pass exit %d\n%s", got.code, got.logs)
			}
			if recovered {
				claim := newClaim(1, "claim-uid-1b", "pv-1b")
				for _, err := range []error{
					cs.Tracker().Delete(pvcResource, testNS, claim1),
					cs.Tracker().Delete(podResource, testNS, pod1),
					cs.Tracker().Add(claim),
					cs.Tracker().Create(pvResource, newVolume(claim, "node-0", nodeAfter), ""),
					cs.Tracker().Add(newPod(w.set, 1, "pod-uid-1b", "node-0")),
				} {
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			cs.ClearActions()
			d, code := stale.execute(ctx, plan)
			if code != 1 || d.Action != Blocked || d.Reason != "recheck_changed" {
				t.Fatalf("stale execute = %s/%s exit %d (%s)", d.Action, d.Reason, code, d.Detail)
			}
			if writes := deletes(t, cs); len(writes) != 0 {
				t.Fatalf("stale pass sent %v", writes)
			}
		})
	}
}
