package reconciler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Observation is everything one pass reads. Every object is fetched by exact
// name; a nil pointer means the API server answered with a Kubernetes NotFound
// for that name.
type Observation struct {
	Set      *appsv1.StatefulSet
	Ordinals []OrdinalObservation
}

// OrdinalObservation holds the objects of one desired ordinal. Volume is read
// only for a claim that names one, and Node only when Volume pins exactly one
// node (NodeName); decide re-derives both before trusting them.
type OrdinalObservation struct {
	Ordinal   int
	PodName   string
	ClaimName string
	Pod       *corev1.Pod
	Claim     *corev1.PersistentVolumeClaim
	Volume    *corev1.PersistentVolume
	NodeName  string
	Node      *corev1.Node
}

func podName(set string, ordinal int) string { return set + "-" + strconv.Itoa(ordinal) }

func claimName(template, pod string) string { return template + "-" + pod }

// observe reads the target set and, for a supported set, every desired
// ordinal. It never mutates and fails on any error other than NotFound.
func (r *Reconciler) observe(ctx context.Context) (Observation, error) {
	ns, name := r.cfg.Namespace, r.cfg.StatefulSetName
	set, err := get(ctx, r, "statefulsets", ns, name, r.client.AppsV1().StatefulSets(ns).Get)
	if err != nil {
		return Observation{}, err
	}
	obs := Observation{Set: set}
	replicas, verdict := assessSet(r.cfg, set)
	if verdict != nil {
		return obs, nil
	}

	core := r.client.CoreV1()
	for i := range int(replicas) {
		o := OrdinalObservation{Ordinal: i, PodName: podName(name, i)}
		o.ClaimName = claimName(r.cfg.ClaimTemplate, o.PodName)

		if o.Claim, err = get(ctx, r, "persistentvolumeclaims", ns, o.ClaimName, core.PersistentVolumeClaims(ns).Get); err != nil {
			return Observation{}, err
		}
		if o.Pod, err = get(ctx, r, "pods", ns, o.PodName, core.Pods(ns).Get); err != nil {
			return Observation{}, err
		}
		if o.Claim != nil && o.Claim.Spec.VolumeName != "" {
			if o.Volume, err = get(ctx, r, "persistentvolumes", "", o.Claim.Spec.VolumeName, core.PersistentVolumes().Get); err != nil {
				return Observation{}, err
			}
		}
		if o.Volume != nil {
			if node, affinityErr := pinnedNode(o.Volume); affinityErr == nil {
				o.NodeName = node
				if o.Node, err = get(ctx, r, "nodes", "", node, core.Nodes().Get); err != nil {
					return Observation{}, err
				}
			}
		}
		obs.Ordinals = append(obs.Ordinals, o)
	}
	return obs, nil
}

// APIError is a failed or untrustworthy API request. It carries the request,
// a failure class and the client error text, never a request or response body.
type APIError struct {
	Verb, Resource, Namespace, Name string
	Class                           string
	Err                             error
}

func (e *APIError) Error() string {
	target := e.Resource + "/" + e.Name
	if e.Namespace != "" {
		target = e.Namespace + "/" + target
	}
	return fmt.Sprintf("%s %s: %s: %v", e.Verb, target, e.Class, e.Err)
}

func (e *APIError) Unwrap() error { return e.Err }

var errMalformed = errors.New("malformed response")

// get fetches one object by name within the per-call timeout. It returns nil
// only for a genuine Kubernetes NotFound about that exact object, and rejects
// a response that describes a different object.
func get[T interface {
	comparable
	metav1.Object
}](ctx context.Context, r *Reconciler, resource, ns, name string, fn func(context.Context, string, metav1.GetOptions) (T, error)) (T, error) {
	var zero T
	fail := func(err error) (T, error) {
		return zero, &APIError{Verb: "get", Resource: resource, Namespace: ns, Name: name, Class: classify(err), Err: err}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	callCtx, cancel := context.WithTimeout(ctx, r.callTimeout)
	defer cancel()

	obj, err := fn(callCtx, name, metav1.GetOptions{})
	switch {
	case err != nil && isNotFound(err, resource, name):
		return zero, nil
	case err != nil:
		return fail(err)
	case obj == zero:
		return fail(fmt.Errorf("%w: empty object", errMalformed))
	case obj.GetName() != name || obj.GetNamespace() != ns:
		return fail(fmt.Errorf("%w: returned %s/%s", errMalformed, obj.GetNamespace(), obj.GetName()))
	case obj.GetUID() == "":
		return fail(fmt.Errorf("%w: object has no UID", errMalformed))
	}
	return obj, nil
}

// isNotFound accepts only a Status the API server returned about the requested
// object. client-go also maps a bare 404 from anything on the path (a proxy, a
// misrouted URL) to NotFound; that is not evidence the object is gone.
func isNotFound(err error, resource, name string) bool {
	if !apierrors.IsNotFound(err) || apierrors.IsUnexpectedServerError(err) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	d := status.Status().Details
	return d != nil && d.Name == name && d.Kind == resource
}

// classify names the failure for logs; every class fails the pass the same way.
func classify(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, errMalformed):
		return "malformed_response"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case apierrors.IsUnexpectedServerError(err):
		return "unexpected_response"
	case apierrors.IsConflict(err):
		return "conflict"
	case apierrors.IsNotFound(err):
		return "not_found"
	case apierrors.IsForbidden(err):
		return "forbidden"
	case apierrors.IsUnauthorized(err):
		return "unauthorized"
	case apierrors.IsTooManyRequests(err):
		return "throttled"
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return "timeout"
	case apierrors.IsInternalError(err), apierrors.IsServiceUnavailable(err):
		return "server_error"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return "http_" + strconv.Itoa(int(status.Status().Code))
	}
	return "transport"
}
