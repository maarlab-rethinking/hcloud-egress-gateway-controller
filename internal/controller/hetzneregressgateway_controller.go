/*
Copyright 2026 Maarlab Rethinking.
Licensed under the Apache License, Version 2.0 (the "License").
*/

package controller

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	egressv1alpha1 "github.com/maarlab-rethinking/hcloud-egress-gateway-controller/api/v1alpha1"
	"github.com/maarlab-rethinking/hcloud-egress-gateway-controller/internal/backend"
	"github.com/maarlab-rethinking/hcloud-egress-gateway-controller/internal/hcloud"
	"github.com/maarlab-rethinking/hcloud-egress-gateway-controller/internal/names"
)

const crLabelKey = "egress.maarlab.dev/cr"

// Reconciler turns a HetznerEgressGateway into a running egress path.
type Reconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	HCloud          hcloud.Client
	AgentImage      string
	AgentResources  corev1.ResourceRequirements // requests and limits of the agent container
	AgentSA         string                      // ServiceAccount the agent pods run under (has node RBAC)
	Namespace       string                      // where agent StatefulSets are created (controller ns)
	TokenSecretName string
	TokenSecretKey  string
}

// RBAC for the ClusterRole is generated from these markers by `make manifests`. The
// ClusterRole is shared by the controller and the agents it spawns (same
// ServiceAccount); leader-election Leases and the hcloud token Secret are namespaced
// and stay in the hand-written Role/RoleBinding — they need no cluster scope.
//
// These MUST be a package-level (floating) comment, separated by a blank line from the
// Reconcile doc below: controller-gen only collects kubebuilder:rbac markers from
// package-level comments, not from a declaration's doc comment.
//
// +kubebuilder:rbac:groups=egress.maarlab.dev,resources=hetzneregressgateways,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=egress.maarlab.dev,resources=hetzneregressgateways/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=egress.maarlab.dev,resources=hetzneregressgateways/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cilium.io,resources=ciliumegressgatewaypolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives the CR to its desired state:
//
//  1. Resolve the floating IP set (BYO adopt / managed create-if-missing, keyed by
//     label, never recreated).
//  2. Ensure the agent StatefulSet (replicas = len(IPs), anti-affinity, ordinal→IP env).
//  3. Ensure the egress-redirect backend resource (cilium policy / none for host-routing).
//  4. Release the managed floating IPs the spec no longer asks for: unassign them
//     (Retain) or delete them (Delete).
//  5. GC node labels of recycled or not-Ready gateways + publish status from live labels.
//  6. Finalizer honoring spec.managed.reclaimPolicy on deletion.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := log.FromContext(ctx)

	var heg egressv1alpha1.HetznerEgressGateway
	if err := r.Get(ctx, req.NamespacedName, &heg); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !heg.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, &heg)
	}
	if controllerutil.AddFinalizer(&heg, names.Finalizer) {
		if err := r.Update(ctx, &heg); err != nil {
			return ctrl.Result{}, err
		}
	}

	regions, err := r.resolveIPs(ctx, &heg)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolve floating IPs: %w", err)
	}
	if err := r.ensureStatefulSets(ctx, &heg, regions); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensure statefulsets: %w", err)
	}
	if err := r.ensureBackend(ctx, &heg, regions); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensure backend: %w", err)
	}
	if err := r.releaseSurplusIPs(ctx, &heg, regions); err != nil {
		return ctrl.Result{}, fmt.Errorf("release surplus floating IPs: %w", err)
	}
	if err := r.gcAndStatus(ctx, &heg); err != nil {
		return ctrl.Result{}, err
	}

	total := 0
	for _, reg := range regions {
		total += len(reg.ips)
	}
	l.Info("reconciled", "floatingIPs", total, "regions", len(regions), "ready", heg.Status.ReadyGateways)
	return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
}

// regionIPs is a Hetzner location and the floating IPs homed there.
type regionIPs struct {
	location string
	ips      []hcloud.FloatingIP
}

func (r *Reconciler) resolveIPs(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway) ([]regionIPs, error) {
	if m := heg.Spec.Managed; m != nil {
		out := make([]regionIPs, 0, len(m.Regions))
		for _, reg := range m.Regions {
			ri := regionIPs{location: reg.Location}
			for i := 0; i < reg.Count; i++ {
				fip, err := r.HCloud.EnsureManaged(ctx, heg.Name, reg.Location, i, m.Type, m.Labels)
				if err != nil {
					return nil, err
				}
				ri.ips = append(ri.ips, fip)
			}
			out = append(out, ri)
		}
		return out, nil
	}
	// BYO: adopt each address and group by its (API-discovered) home location so each
	// region's agents can be pinned to nodes there.
	byLoc := map[string]*regionIPs{}
	var order []string
	for _, addr := range heg.Spec.FloatingIPs {
		fip, err := r.HCloud.GetByAddress(ctx, addr)
		if err != nil {
			return nil, err
		}
		loc := fip.Location
		if _, ok := byLoc[loc]; !ok {
			byLoc[loc] = &regionIPs{location: loc}
			order = append(order, loc)
		}
		byLoc[loc].ips = append(byLoc[loc].ips, fip)
	}
	out := make([]regionIPs, 0, len(order))
	for _, loc := range order {
		out = append(out, *byLoc[loc])
	}
	return out, nil
}

// ensureStatefulSets ensures one agent StatefulSet per region (pinned to that region's
// nodes) and deletes StatefulSets for regions no longer in the spec.
func (r *Reconciler) ensureStatefulSets(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway, regions []regionIPs) error {
	wanted := map[string]bool{}
	for _, reg := range regions {
		wanted[names.AgentName(heg.Name, reg.location)] = true
		if err := r.ensureStatefulSet(ctx, heg, reg); err != nil {
			return err
		}
	}
	var list appsv1.StatefulSetList
	if err := r.List(ctx, &list, client.InNamespace(r.Namespace),
		client.MatchingLabels{crLabelKey: heg.Name}); err != nil {
		return err
	}
	for i := range list.Items {
		s := &list.Items[i]
		if !wanted[s.Name] {
			if err := r.Delete(ctx, s); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func (r *Reconciler) ensureStatefulSet(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway, reg regionIPs) error {
	name := names.AgentName(heg.Name, reg.location)
	replicas := int32(len(reg.ips))
	sel := map[string]string{
		"app.kubernetes.io/name": "egress-agent",
		crLabelKey:               heg.Name,
		names.RegionSelectorKey:  reg.location,
	}

	// Ordered "id:addr" list the agent indexes by its StatefulSet ordinal.
	parts := make([]string, len(reg.ips))
	for i, ip := range reg.ips {
		parts[i] = fmt.Sprintf("%d:%s", ip.ID, ip.Address)
	}
	ipList := strings.Join(parts, ",")

	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		priv := true
		rootUID := int64(0)
		sts.Labels = map[string]string{crLabelKey: heg.Name, names.RegionSelectorKey: reg.location}
		sts.Spec.Replicas = &replicas
		sts.Spec.ServiceName = name
		sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: sel}
		sts.Spec.Template.Labels = sel
		sts.Spec.Template.Spec.HostNetwork = true
		sts.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
		sts.Spec.Template.Spec.ServiceAccountName = r.AgentSA
		// Pin this region's agents to nodes in that location — a floating IP only
		// assigns to a server in its home location.
		sts.Spec.Template.Spec.NodeSelector = map[string]string{names.RegionLabelKey: reg.location}
		sts.Spec.Template.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   "kubernetes.io/hostname",
				LabelSelector: &metav1.LabelSelector{MatchLabels: sel},
			}},
		}}
		sts.Spec.Template.Spec.Containers = []corev1.Container{{
			Name:      "agent",
			Image:     r.AgentImage,
			Args:      []string{"agent"},
			Resources: *r.AgentResources.DeepCopy(),
			// The agent modifies host networking (create egr0, add the floating IP),
			// which needs CAP_NET_ADMIN in the process's EFFECTIVE set. That requires
			// running as ROOT: a privileged container running as non-root (the distroless
			// image's default UID 65532) has an empty effective-cap set and gets EPERM.
			// runAsUser 0 + privileged gives the full effective caps. seLinuxOptions spc_t
			// is defensive: a no-op under permissive SELinux, required if it's enforcing.
			SecurityContext: &corev1.SecurityContext{
				Privileged:     &priv,
				RunAsUser:      &rootUID,
				RunAsGroup:     &rootUID,
				SELinuxOptions: &corev1.SELinuxOptions{Type: "spc_t"},
			},
			Env: []corev1.EnvVar{
				{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
				{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}},
				{Name: "EGRESS_CR", Value: heg.Name},
				{Name: "EGRESS_INTERFACE", Value: ifaceOf(heg)},
				{Name: "EGRESS_BACKEND", Value: string(backendOf(heg))},
				{Name: "EGRESS_FLOATING_IPS", Value: ipList},
				{Name: "HCLOUD_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: r.TokenSecretName},
					Key:                  r.TokenSecretKey,
				}}},
			},
		}}
		return controllerutil.SetControllerReference(heg, sts, r.Scheme)
	})
	return err
}

// ensureBackend renders the backend's egress-redirect object (a single CiliumEgressGatewayPolicy
// in egressIP mode for the cilium backend; none for host-routing) and server-side applies it.
// It owns the object with ForceOwnership, so upgrading in place from the older interface-mode
// policy of the same name drops the stale interface field and installs egressIP instead.
func (r *Reconciler) ensureBackend(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway, regions []regionIPs) error {
	var egressIPs []string
	for _, reg := range regions {
		for _, ip := range reg.ips {
			egressIPs = append(egressIPs, ip.Address)
		}
	}
	obj, err := backend.For(heg).Render(heg, egressIPs)
	if err != nil || obj == nil {
		return err
	}
	if err := controllerutil.SetControllerReference(heg, obj, r.Scheme); err != nil {
		return err
	}
	return r.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj),
		client.FieldOwner("hcloud-egress-gateway-controller"), client.ForceOwnership)
}

// releaseSurplusIPs handles the managed floating IPs labelled for this gateway that the
// spec no longer asks for, after the backend has stopped routing through them. Deleting
// the agent StatefulSet of a removed region does not detach its address, which would
// stay assigned to the old gateway node and keep the node looking like an egress host to
// Hetzner. With Retain the address is unassigned and listed in
// status.retainedFloatingIPs, for someone to delete in Hetzner (and from the allow-list)
// or to ask for again; with Delete it is deleted. BYO addresses are never touched: the
// controller did not create them.
func (r *Reconciler) releaseSurplusIPs(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway, regions []regionIPs) error {
	m := heg.Spec.Managed
	if m == nil {
		heg.Status.RetainedFloatingIPs = nil
		return nil
	}
	wanted := map[int64]bool{}
	for _, reg := range regions {
		for _, ip := range reg.ips {
			wanted[ip.ID] = true
		}
	}
	managed, err := r.HCloud.ListManaged(ctx, heg.Name)
	if err != nil {
		return err
	}
	var retained []string
	for _, fip := range managed {
		if wanted[fip.ID] {
			continue
		}
		if m.ReclaimPolicy == egressv1alpha1.ReclaimDelete {
			if err := r.HCloud.Delete(ctx, fip.ID); err != nil {
				return err
			}
			log.FromContext(ctx).Info("deleted floating IP no longer in spec", "address", fip.Address)
			continue
		}
		if fip.AssignedToID != 0 {
			if err := r.HCloud.Unassign(ctx, fip.ID); err != nil {
				return err
			}
			log.FromContext(ctx).Info("unassigned floating IP no longer in spec; retained in Hetzner", "address", fip.Address)
		}
		retained = append(retained, fip.Address)
	}
	heg.Status.RetainedFloatingIPs = retained
	return nil
}

func (r *Reconciler) gcAndStatus(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway) error {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabels{names.NodeLabelKey: heg.Name}); err != nil {
		return err
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(r.Namespace),
		client.MatchingLabels{crLabelKey: heg.Name}); err != nil {
		return err
	}
	agentNodes := map[string]bool{}
	for i := range pods.Items {
		if n := pods.Items[i].Spec.NodeName; n != "" {
			agentNodes[n] = true
		}
	}

	var status []egressv1alpha1.FloatingIPStatus
	for i := range nodes.Items {
		n := &nodes.Items[i]
		// Drop the labels of a node that is no longer a live gateway: recycled without
		// graceful cleanup (no agent pod), or not Ready. A dead node's agent pod stays in
		// the API, bound to it, until the Node object goes, and while the labels stay the
		// policy keeps sending that gateway's pods into it; removed, Cilium moves them to
		// the remaining gateways at once. The agent leaves the labels off while its node is
		// not Ready, and puts them back when it is.
		if !agentNodes[n.Name] || !names.NodeReady(n) {
			patch := client.MergeFrom(n.DeepCopy())
			delete(n.Labels, names.NodeLabelKey)
			delete(n.Labels, names.FloatingIPLabelKey)
			if err := r.Patch(ctx, n, patch); err != nil {
				return err
			}
			continue
		}
		status = append(status, egressv1alpha1.FloatingIPStatus{
			Address:      n.Labels[names.FloatingIPLabelKey],
			AssignedNode: n.Name,
		})
	}

	heg.Status.FloatingIPs = status
	heg.Status.ReadyGateways = len(status)
	return r.Status().Update(ctx, heg)
}

func (r *Reconciler) finalize(ctx context.Context, heg *egressv1alpha1.HetznerEgressGateway) error {
	if !controllerutil.ContainsFinalizer(heg, names.Finalizer) {
		return nil
	}
	// Delete removes every managed address labelled for the gateway, including those a
	// lowered spec had already retained, not just the ones it asks for now.
	if m := heg.Spec.Managed; m != nil && m.ReclaimPolicy == egressv1alpha1.ReclaimDelete {
		managed, err := r.HCloud.ListManaged(ctx, heg.Name)
		if err != nil {
			return err
		}
		for _, fip := range managed {
			if err := r.HCloud.Delete(ctx, fip.ID); err != nil {
				return err
			}
		}
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabels{names.NodeLabelKey: heg.Name}); err == nil {
		for i := range nodes.Items {
			n := &nodes.Items[i]
			patch := client.MergeFrom(n.DeepCopy())
			delete(n.Labels, names.NodeLabelKey)
			delete(n.Labels, names.FloatingIPLabelKey)
			_ = r.Patch(ctx, n, patch)
		}
	}
	controllerutil.RemoveFinalizer(heg, names.Finalizer)
	return r.Update(ctx, heg)
}

// SetupWithManager wires the controller, its owned StatefulSet, and node watches.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.HCloud == nil {
		return fmt.Errorf("hcloud client not configured")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&egressv1alpha1.HetznerEgressGateway{}).
		Owns(&appsv1.StatefulSet{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.nodeToCRs)).
		Complete(r)
}

// nodeToCRs re-reconciles the CR a node is (was) a gateway for, on node churn.
func (r *Reconciler) nodeToCRs(_ context.Context, obj client.Object) []ctrl.Request {
	if cr, ok := obj.GetLabels()[names.NodeLabelKey]; ok && cr != "" {
		return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: cr}}}
	}
	return nil
}

func ifaceOf(heg *egressv1alpha1.HetznerEgressGateway) string {
	if heg.Spec.EgressInterface != "" {
		return heg.Spec.EgressInterface
	}
	return "egr0"
}

func backendOf(heg *egressv1alpha1.HetznerEgressGateway) egressv1alpha1.EgressBackend {
	if heg.Spec.Backend != "" {
		return heg.Spec.Backend
	}
	return egressv1alpha1.BackendCilium
}

// Run starts the controller manager (leader-elected). Invoked by `... controller`.
func Run(args []string) {
	fs := flag.NewFlagSet("controller", flag.ExitOnError)
	var (
		metricsAddr = fs.String("metrics-bind-address", ":8080", "metrics endpoint")
		probeAddr   = fs.String("health-probe-bind-address", ":8081", "health probe endpoint")
		leaderElect = fs.Bool("leader-elect", false, "enable leader election")
		agentImage  = fs.String("agent-image", "", "image for the per-node agent pods")
		agentRes    = fs.String("agent-resources", "", "requests and limits of the agent container, as JSON (default: $AGENT_RESOURCES)")
	)
	_ = fs.Parse(args)

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	l := ctrl.Log.WithName("setup")

	token := os.Getenv("HCLOUD_TOKEN")
	if token == "" {
		l.Error(fmt.Errorf("HCLOUD_TOKEN is empty"), "missing Hetzner Cloud token")
		os.Exit(1)
	}
	image := *agentImage
	if env := os.Getenv("AGENT_IMAGE"); image == "" && env != "" {
		image = env
	}

	resources, err := parseResources(*agentRes, os.Getenv("AGENT_RESOURCES"))
	if err != nil {
		l.Error(err, "invalid agent resources")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	utilruntimeMust(clientgoscheme.AddToScheme(scheme))
	utilruntimeMust(egressv1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect,
		LeaderElectionID:       "hcloud-egress-gateway-controller.egress.maarlab.dev",
	})
	if err != nil {
		l.Error(err, "unable to start manager")
		os.Exit(1)
	}

	r := &Reconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		HCloud:          hcloud.New(token),
		AgentImage:      image,
		AgentResources:  resources,
		AgentSA:         envOr("AGENT_SERVICE_ACCOUNT", "hcloud-egress-gateway-controller"),
		Namespace:       envOr("POD_NAMESPACE", "egress-system"),
		TokenSecretName: envOr("HCLOUD_TOKEN_SECRET_NAME", "hcloud-egress-token"),
		TokenSecretKey:  envOr("HCLOUD_TOKEN_SECRET_KEY", "token"),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		l.Error(err, "unable to set up controller")
		os.Exit(1)
	}

	l.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		l.Error(err, "manager exited with error")
		os.Exit(1)
	}
}

// parseResources reads the agent container's requests and limits from the flag, or else
// from the environment, as the JSON of a ResourceRequirements. Neither leaves the agent
// without resources, as before the setting existed.
func parseResources(flagValue, envValue string) (corev1.ResourceRequirements, error) {
	var res corev1.ResourceRequirements
	raw := flagValue
	if raw == "" {
		raw = envValue
	}
	if raw == "" {
		return res, nil
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return res, fmt.Errorf("parse agent resources %q: %w", raw, err)
	}
	return res, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func utilruntimeMust(err error) {
	if err != nil {
		panic(err)
	}
}
