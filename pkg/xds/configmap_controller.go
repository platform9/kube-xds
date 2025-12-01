package xds

import (
	"context"
	"fmt"
	"strconv"
	"time"

	bootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	apitypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	LabelXDSKind = "xds.pf9.io/kind"
)

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

type ConfigMapReconciler struct {
	Client        client.Client
	Scheme        *runtime.Scheme
	SnapshotCache cache.SnapshotCache
	ConfigClient  ConfigClient
}

// SetupWithManager sets up the controller with the Manager.
func (r *ConfigMapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	hasLabel, err := predicate.LabelSelectorPredicate(metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      LabelXDSKind,
				Operator: metav1.LabelSelectorOpExists,
			},
		},
	})
	if err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.ConfigMap{}).
		WithEventFilter(hasLabel).
		Complete(r)
}

func (r *ConfigMapReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)
	log.Info("Reconciling all available ConfigMap(s) here", "context obtained", ctx, "request obtained", req)

	// List all ConfigMaps in the same namespace that have the LabelXDSKind label
	var cmList corev1.ConfigMapList
	if err := r.Client.List(
		ctx, 
		&cmList, 
		client.InNamespace(req.Namespace), 
		client.MatchingLabels(map[string]string{
			LabelXDSKind: "",
		}),
	); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Nos of configMaps available", "cmList.Items count", len(cmList.Items))

	// Aggregate bootstrap configurations across all labeled ConfigMaps
	aggregated := &bootstrapv3.Bootstrap{StaticResources: &bootstrapv3.Bootstrap_StaticResources{}}
	labeledCount := 0
	for index, item := range cmList.Items {
		if item.Name == "ngpc-frontproxy-xds" {
			continue // Just to ensure that old configmap is not aggregated while iterating over new configmaps list
		}
		log.Info("Configmap item received for index", "Index", index, "item", item)
		labeledCount++
		cfg, err := r.ConfigClient.Get(ctx, apitypes.NamespacedName{Namespace: item.Namespace, Name: item.Name})

		log.Info("configmap client", "cfg", cfg)

		if err != nil {
			return ctrl.Result{}, err
		}
		mergeBootstrap(aggregated, cfg)
	}

	if labeledCount == 0 {
		log.Info("No labeled ConfigMaps found; nothing to reconcile", "namespace", req.Namespace)
		// Requeue for 10 seconds to wait for the target ConfigMaps to be created.
        return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Ensure we have a node id to target the snapshot
	if aggregated.Node == nil || aggregated.Node.Id == "" {
		return ctrl.Result{}, fmt.Errorf("no node.id found in aggregated configs in namespace %s", req.Namespace)
	}

	// Use a synthetic version derived from current time to represent the aggregating state
	version := strconv.FormatInt(time.Now().UnixNano(), 10)

	log.Info("Version obtained for snapshot", "version", version)

	snapshot, err := cache.NewSnapshot(version, ToMap(aggregated))
	if err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Snapshot received", "snapshot", snapshot)

	if err := snapshot.Consistent(); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Setting aggregated snapshot", "nodeID", aggregated.Node.Id, "configMaps", labeledCount)
	if err := r.SnapshotCache.SetSnapshot(ctx, aggregated.Node.Id, snapshot); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Configmap controller reconciled successfully with new snapshot")
	return ctrl.Result{}, nil
}

func mergeBootstrap(dst, src *bootstrapv3.Bootstrap) {
	if src == nil {
		return
	}
	if dst.StaticResources == nil {
		dst.StaticResources = &bootstrapv3.Bootstrap_StaticResources{}
	}
	// Use the first non-nil Node as the target. If others differ, we still aggregate resources but keep the first Node.
	if dst.Node == nil && src.Node != nil {
		dst.Node = src.Node
	}
	if src.StaticResources != nil {
		dst.StaticResources.Clusters = append(dst.StaticResources.Clusters, src.StaticResources.Clusters...)
		dst.StaticResources.Listeners = append(dst.StaticResources.Listeners, src.StaticResources.Listeners...)
		dst.StaticResources.Secrets = append(dst.StaticResources.Secrets, src.StaticResources.Secrets...)
	}
}