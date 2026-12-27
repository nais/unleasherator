package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	unleashv1 "github.com/nais/unleasherator/api/v1"
	"github.com/nais/unleasherator/internal/federation"
	"github.com/nais/unleasherator/internal/o11y"
	"github.com/nais/unleasherator/internal/resources"
	"github.com/nais/unleasherator/internal/unleashclient"
	"github.com/nais/unleasherator/internal/utils"
)

const (
	unleashFinalizer                  = "unleash.nais.io/finalizer"
	unleashPublishMetricStatusSending = "sending"
	unleashPublishMetricStatusSuccess = "success"
	unleashPublishMetricStatusFailed  = "failed"
	unleashPublishMetricStatusSkipped = "skipped"
)

var errUnleashGenerationChanged = errors.New("unleash generation changed during reconciliation")

var (
	// Unleash controller timings - prefixed to avoid conflicts with other controllers
	unleashDeploymentRequeueAfter  = 10 * time.Second
	unleashControllerRequeueAfter  = 60 * time.Second // Poll ReleaseChannel status for image changes
	unleashControllerRequeueJitter = 15 * time.Second // Jitter to spread reconciliations
	unleashConnectionRetryDelay    = 5 * time.Second

	// unleashStatus is a Prometheus metric which will be used to expose the status of the Unleash instances
	unleashStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unleasherator_unleash_status",
			Help: "Status of Unleash instances",
		},
		[]string{"namespace", "name", "status", "version", "release_channel"},
	)

	unleashPublished = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "unleasherator_federation_published_total",
			Help: "Number of Unleash federation messages published with status",
		},
		[]string{"state", "status"},
	)
)

func init() {
	metrics.Registry.MustRegister(unleashStatus, unleashPublished)
}

// UnleashReconciler reconciles a Unleash object
type UnleashReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	Recorder          record.EventRecorder
	OperatorNamespace string
	Federation        UnleashFederation
	Tracer            trace.Tracer
}

type UnleashFederation struct {
	Enabled   bool
	Publisher federation.Publisher
}

//+kubebuilder:rbac:groups=unleash.nais.io,resources=unleashes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=unleash.nais.io,resources=unleashes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=unleash.nais.io,resources=unleashes/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses/finalizers,verbs=update
//+kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete

func (r *UnleashReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	spanOpts := o11y.ReconcilerAttributes(ctx, req)
	ctx, span := r.Tracer.Start(ctx, "Reconcile Unleash", spanOpts...)
	defer span.End()

	log := log.FromContext(ctx).WithName("unleash").WithValues("TraceID", span.SpanContext().TraceID())
	log.Info("Starting reconciliation of Unleash")

	unleash := &unleashv1.Unleash{}
	err := r.Get(ctx, req.NamespacedName, unleash)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Unleash resource not found. Ignoring since object must be deleted")
			unleashStatus.DeletePartialMatch(prometheus.Labels{"namespace": req.Namespace, "name": req.Name})
			return ctrl.Result{Requeue: false}, nil
		}
		log.Error(err, "Failed to get Unleash")
		return ctrl.Result{}, err
	}
	reconciledGeneration := unleash.Generation

	// Check if marked for deletion
	if unleash.GetDeletionTimestamp() != nil {
		span.AddEvent("Unleash marked for deletion")
		log.Info("Unleash marked for deletion")
		if controllerutil.ContainsFinalizer(unleash, unleashFinalizer) {
			log.Info("Performing Finalizer Operations for Unleash before delete CR")

			// Update status to indicate finalizing
			err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
					return err
				}
				meta.SetStatusCondition(&unleash.Status.Conditions, metav1.Condition{
					Type:    unleashv1.UnleashStatusConditionTypeDegraded,
					Status:  metav1.ConditionUnknown,
					Reason:  "Finalizing",
					Message: "Performing finalizer options",
				})
				return r.Status().Update(ctx, unleash)
			})
			if err != nil {
				log.Error(err, "Failed to update Unleash status")
				return ctrl.Result{}, err
			}

			if err := r.doFinalizerOperationsForUnleash(unleash, ctx, log); err != nil {
				log.Error(err, "Failed to perform finalizer operations for Unleash")
				return ctrl.Result{}, err
			}

			// Update status to indicate finalization complete
			err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
					return err
				}
				meta.SetStatusCondition(&unleash.Status.Conditions, metav1.Condition{
					Type:    unleashv1.UnleashStatusConditionTypeDegraded,
					Status:  metav1.ConditionTrue,
					Reason:  "Finalizing",
					Message: fmt.Sprintf("Finalizer operations for Unleash %s name were successfully accomplished", unleash.Name),
				})
				return r.Status().Update(ctx, unleash)
			})
			if err != nil {
				log.Error(err, "Failed to update Unleash status")
				return ctrl.Result{}, err
			}

			// Remove finalizer
			err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
					return err
				}
				if !controllerutil.ContainsFinalizer(unleash, unleashFinalizer) {
					return nil // Already removed
				}
				controllerutil.RemoveFinalizer(unleash, unleashFinalizer)
				return r.Update(ctx, unleash)
			})
			if err != nil {
				log.Error(err, "Failed to remove finalizer for Unleash")
				return ctrl.Result{}, err
			}
		}

		return ctrl.Result{Requeue: false}, nil
	}

	// Set status to unknown if no status is set
	if len(unleash.Status.Conditions) == 0 {
		span.AddEvent("Setting status as unknown for Unleash")
		log.Info("Setting status as unknown for Unleash")

		err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
				return err
			}
			if len(unleash.Status.Conditions) > 0 {
				return nil // Already has conditions
			}
			meta.SetStatusCondition(&unleash.Status.Conditions, metav1.Condition{
				Type:               unleashv1.UnleashStatusConditionTypeReconciled,
				Status:             metav1.ConditionUnknown,
				ObservedGeneration: reconciledGeneration,
				Reason:             "Reconciling",
				Message:            "Starting reconciliation",
			})
			return r.Status().Update(ctx, unleash)
		})
		if err != nil {
			log.Error(err, "Failed to update Unleash status")
			return ctrl.Result{}, err
		}

		if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
			log.Error(err, "Failed to get Unleash")
			return ctrl.Result{}, err
		}
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(unleash, unleashFinalizer) {
		span.AddEvent("Adding finalizer for Unleash")
		log.Info("Adding finalizer for Unleash")

		err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
				return err
			}
			if controllerutil.ContainsFinalizer(unleash, unleashFinalizer) {
				return nil // Already has finalizer
			}
			controllerutil.AddFinalizer(unleash, unleashFinalizer)
			return r.Update(ctx, unleash)
		})

		if err != nil {
			log.Error(err, "Failed to update Unleash to add finalizer")
			return ctrl.Result{}, err
		}

		if err := r.Get(ctx, req.NamespacedName, unleash); err != nil {
			log.Error(err, "Failed to get Unleash")
			return ctrl.Result{}, err
		}
	}

	var res ctrl.Result

	span.AddEvent("Reconciling Secrets")
	res, err = r.reconcileSecrets(ctx, unleash)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "Failed to reconcile Secrets")
		_ = r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to reconcile Secrets")
		return ctrl.Result{}, err
	} else if res.RequeueAfter > 0 {
		return res, nil
	}

	span.AddEvent("Reconciling NetworkPolicy")
	res, err = r.reconcileNetworkPolicy(ctx, unleash)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "Failed to reconcile NetworkPolicy")
		_ = r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to reconcile NetworkPolicy")
		return ctrl.Result{}, err
	} else if res.RequeueAfter > 0 {
		return res, nil
	}

	span.AddEvent("Reconciling Deployment")
	res, err = r.reconcileDeployment(ctx, unleash, reconciledGeneration)
	if err != nil {
		if errors.Is(err, errUnleashGenerationChanged) {
			log.Info("Unleash generation changed while reconciling Deployment; requeuing")
			return ctrl.Result{Requeue: true}, nil
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, "Failed to reconcile Deployment")
		_ = r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to reconcile Deployment")
		return ctrl.Result{}, err
	} else if res.RequeueAfter > 0 {
		return res, nil
	}

	span.AddEvent("Reconciling Service")
	res, err = r.reconcileService(ctx, unleash)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "Failed to reconcile Service")
		_ = r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to reconcile Service")
		return ctrl.Result{}, err
	} else if res.RequeueAfter > 0 {
		return res, nil
	}

	span.AddEvent("Reconciling Ingresses")
	res, err = r.reconcileIngresses(ctx, unleash)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "Failed to reconcile Ingresses")
		_ = r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to reconcile Ingresses")
		return ctrl.Result{}, err
	} else if res.RequeueAfter > 0 {
		return res, nil
	}

	span.AddEvent("Reconciling ServiceMonitor")
	res, err = r.reconcileServiceMonitor(ctx, unleash)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "Failed to reconcile ServiceMonitor")
		_ = r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to reconcile ServiceMonitor")
		return ctrl.Result{}, err
	} else if res.RequeueAfter > 0 {
		return res, nil
	}

	// Re-fetch Unleash instance before update the status
	err = r.Get(ctx, req.NamespacedName, unleash)
	if err != nil {
		log.Error(err, "Failed to get Unleash")
		return ctrl.Result{}, err
	}

	deployment := &appsv1.Deployment{}
	if err := r.Client.Get(ctx, req.NamespacedName, deployment); err != nil {
		if statusErr := r.updateStatusReconcileFailed(ctx, unleash, reconciledGeneration, err, "Failed to get Deployment status"); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}

	if failureReason, failed := utils.DeploymentFailure(deployment); failed {
		failure := fmt.Errorf("deployment reported failure: %s", failureReason)
		if err := r.updateStatusDeploymentFailed(ctx, unleash, reconciledGeneration, failure, fmt.Sprintf("Deployment rollout failed: %s", failureReason)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: unleashControllerRequeueAfter}, nil
	}

	if !utils.DeploymentIsReady(deployment) {
		if err := r.updateStatusReconcileProgressing(ctx, unleash, reconciledGeneration); err != nil {
			return ctrl.Result{}, err
		}
		log.V(1).Info("Deployment rollout is still progressing")
		return ctrl.Result{RequeueAfter: unleashDeploymentRequeueAfter}, nil
	}

	// Set the reconcile status of the Unleash instance to available
	log.Info("Successfully reconciled Unleash resources")
	if err = r.updateStatusReconcileSuccess(ctx, unleash, reconciledGeneration); err != nil {
		if errors.Is(err, errUnleashGenerationChanged) {
			log.Info("Unleash generation changed before reconcile status update; requeuing")
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	span.AddEvent("Testing connection to Unleash instance")
	stats, err := r.testConnection(unleash, ctx, log)
	if err != nil {
		if err := r.updateStatusConnectionFailed(ctx, unleash, reconciledGeneration, err, "Failed to connect to Unleash instance"); err != nil {
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: unleashConnectionRetryDelay}, nil
	}

	span.SetAttributes(attribute.String("unleash.version", stats.VersionOSS))

	// Set the connection status of the Unleash instance to available
	if err = r.updateStatusConnectionSuccess(ctx, unleash, reconciledGeneration, stats); err != nil {
		if errors.Is(err, errUnleashGenerationChanged) {
			log.Info("Unleash generation changed before connection status update; requeuing")
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	// Publish the Unleash instance to federation if enabled
	if err = r.publish(ctx, unleash); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Reconciliation of Unleash finished")

	// Only requeue periodically if using ReleaseChannel (for pull-based coordination)
	// Instances with CustomImage or default image don't need periodic polling
	if unleash.Spec.ReleaseChannel.Name != "" {
		requeueAfter := utils.RequeueAfterWithJitter(unleashControllerRequeueAfter, unleashControllerRequeueJitter)
		log.V(1).Info("Requeuing for periodic ReleaseChannel polling", "interval", requeueAfter)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	return ctrl.Result{}, nil
}

// publish the Unleash instance to pubsub if federation is enabled.
// It fetches the API token and publishes the instance using the federation publisher.
// If the API token cannot be fetched, it returns an error.
// Publishing is skipped if the instance data hasn't changed since last publish.
func (r *UnleashReconciler) publish(ctx context.Context, unleash *unleashv1.Unleash) error {
	log := log.FromContext(ctx).WithName("publish")

	if !r.Federation.Enabled || !unleash.Spec.Federation.Enabled {
		log.Info("Federation is disabled, skipping publishing")
		return nil
	}

	ctx, span := r.Tracer.Start(ctx, "Publish Federation")
	defer span.End()

	token, err := unleash.AdminToken(ctx, r.Client, r.OperatorNamespace)
	if err != nil {
		unleashPublished.WithLabelValues("provisioned", unleashPublishMetricStatusFailed).Inc()
		log.Error(err, "Failed to fetch API token")
		return fmt.Errorf("publish could not fetch API token: %w", err)
	}

	// Compute hash of the data we're about to publish
	instance := federation.UnleashFederationInstance(unleash, string(token))
	currentHash := federation.ComputeInstanceHash(instance)

	// Skip if nothing has changed since last publish
	if unleash.Status.LastPublishedHash == currentHash {
		log.V(1).Info("Skipping publish, federation data unchanged", "hash", currentHash)
		unleashPublished.WithLabelValues("provisioned", unleashPublishMetricStatusSkipped).Inc()
		return nil
	}

	log.Info("Publishing Unleash instance to federation", "previousHash", unleash.Status.LastPublishedHash, "newHash", currentHash)
	unleashPublished.WithLabelValues("provisioned", unleashPublishMetricStatusSending).Inc()

	err = r.Federation.Publisher.Publish(ctx, unleash, string(token))
	if err != nil {
		unleashPublished.WithLabelValues("provisioned", unleashPublishMetricStatusFailed).Inc()
		return fmt.Errorf("publish could not publish Unleash instance: %w", err)
	}

	// Update status with the hash of what we just published
	unleash.Status.LastPublishedHash = currentHash
	if err := r.Status().Update(ctx, unleash); err != nil {
		// Log but don't fail - the publish succeeded, we just couldn't track it
		// Next reconcile will re-publish which is fine (idempotent)
		log.V(1).Info("Failed to update LastPublishedHash status", "error", err.Error())
	}

	unleashPublished.WithLabelValues("provisioned", unleashPublishMetricStatusSuccess).Inc()
	return nil
}

// finalizeUnleash will perform the required operations before delete the CR.
func (r *UnleashReconciler) doFinalizerOperationsForUnleash(cr *unleashv1.Unleash, ctx context.Context, log logr.Logger) error {
	// Publish removal message to federated clusters.
	//
	// Skipping is recorded rather than silent: an instance deleted while
	// federation was off leaves whatever RemoteUnleash resources earlier
	// publications created, and without a counter the only evidence is a
	// connection alert in another cluster weeks later.
	if !r.Federation.Enabled || !cr.Spec.Federation.Enabled {
		unleashPublished.WithLabelValues("removed", unleashPublishMetricStatusSkipped).Inc()
		log.Info("Federation disabled; not publishing removal",
			"operatorFederation", r.Federation.Enabled,
			"instanceFederation", cr.Spec.Federation.Enabled)
	} else {
		log.Info("Publishing removal message to federation")
		unleashPublished.WithLabelValues("removed", unleashPublishMetricStatusSending).Inc()

		token, err := cr.AdminToken(ctx, r.Client, r.OperatorNamespace)
		if err != nil {
			unleashPublished.WithLabelValues("removed", unleashPublishMetricStatusFailed).Inc()
			log.Error(err, "Failed to fetch admin token for federation removal - remote clusters may have orphaned RemoteUnleash resources")
			r.Recorder.Event(cr, "Warning", "FederationPublishFailed",
				fmt.Sprintf("Failed to fetch admin token for federation removal: %v", err))
		} else {
			if err := r.Federation.Publisher.PublishRemoved(ctx, cr, string(token)); err != nil {
				unleashPublished.WithLabelValues("removed", unleashPublishMetricStatusFailed).Inc()
				log.Error(err, "Failed to publish removal to federation - remote clusters may have orphaned RemoteUnleash resources")
				r.Recorder.Event(cr, "Warning", "FederationPublishFailed",
					fmt.Sprintf("Failed to publish removal to federation: %v", err))
			} else {
				unleashPublished.WithLabelValues("removed", unleashPublishMetricStatusSuccess).Inc()
				log.Info("Successfully published removal message to federation")
			}
		}
	}

	if err := r.deleteSecret(ctx, cr, cr.NamespacedOperatorSecretName(r.OperatorNamespace), log); err != nil {
		return err
	}
	if err := r.deleteSecret(ctx, cr, cr.NamespacedInstanceSecretName(), log); err != nil {
		return err
	}

	r.Recorder.Event(cr, "Warning", "Deleting",
		fmt.Sprintf("Unleash %s is being deleted from the namespace %s",
			cr.Name,
			cr.Namespace))
	return nil
}

func (r *UnleashReconciler) deleteSecret(ctx context.Context, cr *unleashv1.Unleash, key types.NamespacedName, log logr.Logger) error {
	err := r.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: key.Namespace,
		},
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		log.Error(err, "Failed to delete secret", "Secret.Name", key.Name, "Secret.Namespace", key.Namespace)
		r.Recorder.Event(cr, "Warning", "SecretDeleteFailed",
			fmt.Sprintf("Failed to delete secret %s from namespace %s", key.Name, key.Namespace))
		return err
	}
	return nil
}

// reconcileServiceMonitor will ensure that the required ServiceMonitor is created
func (r *UnleashReconciler) reconcileServiceMonitor(ctx context.Context, unleash *unleashv1.Unleash) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("unleash")

	newServiceMonitor, err := resources.ServiceMonitorForUnleash(unleash, r.Scheme)
	if err != nil {
		return ctrl.Result{}, err
	}

	existingServiceMonitor := &monitoringv1.ServiceMonitor{}
	err = r.Get(ctx, unleash.NamespacedName(), existingServiceMonitor)

	if err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to get ServiceMonitor for Unleash", "ServiceMonitor.Namespace", existingServiceMonitor.Namespace, "ServiceMonitor.Name", existingServiceMonitor.Name)
		return ctrl.Result{}, err
	}

	if !unleash.Spec.Prometheus.Enabled {
		if !apierrors.IsNotFound(err) {
			log.Info("Deleting ServiceMonitor", "ServiceMonitor.Namespace", existingServiceMonitor.Namespace, "ServiceMonitor.Name", existingServiceMonitor.Name)
			if err := r.Delete(ctx, existingServiceMonitor); err != nil {
				log.Error(err, "Failed to delete ServiceMonitor for Unleash", "ServiceMonitor.Namespace", existingServiceMonitor.Namespace, "ServiceMonitor.Name", existingServiceMonitor.Name)
				return ctrl.Result{}, err
			}
		}

		return ctrl.Result{}, nil
	}

	// If the ServiceMonitor does not exist, we create it
	if apierrors.IsNotFound(err) {
		log.Info("Creating ServiceMonitor", "ServiceMonitor.Namespace", newServiceMonitor.Namespace, "ServiceMonitor.Name", newServiceMonitor.Name)
		if err := r.Create(ctx, newServiceMonitor); err != nil {
			log.Error(err, "Failed to create new ServiceMonitor", "ServiceMonitor.Namespace", newServiceMonitor.Namespace, "ServiceMonitor.Name", newServiceMonitor.Name)
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// If the ServiceMonitor exists, we check if it needs to be updated
	if !equality.Semantic.DeepDerivative(newServiceMonitor.Spec, existingServiceMonitor.Spec) || !equality.Semantic.DeepEqual(newServiceMonitor.ObjectMeta.Labels, existingServiceMonitor.ObjectMeta.Labels) {
		log.Info("Updating ServiceMonitor", "ServiceMonitor.Namespace", existingServiceMonitor.Namespace, "ServiceMonitor.Name", existingServiceMonitor.Name)

		existingServiceMonitor.Spec = newServiceMonitor.Spec
		existingServiceMonitor.ObjectMeta.Labels = newServiceMonitor.ObjectMeta.Labels

		if err := r.Update(ctx, existingServiceMonitor); err != nil {
			log.Error(err, "Failed to update ServiceMonitor", "ServiceMonitor.Namespace", existingServiceMonitor.Namespace, "ServiceMonitor.Name", existingServiceMonitor.Name)
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

// reconcileNetworkPolicy will ensure that the required network policy is created
func (r *UnleashReconciler) reconcileNetworkPolicy(ctx context.Context, unleash *unleashv1.Unleash) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("unleash")

	newNetPol, err := resources.NetworkPolicyForUnleash(unleash, r.Scheme, r.OperatorNamespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	existingNetPol := &networkingv1.NetworkPolicy{}
	err = r.Get(ctx, unleash.NamespacedName(), existingNetPol)

	if err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to get NetworkPolicy for Unleash", "NetworkPolicy.Namespace", existingNetPol.Namespace, "NetworkPolicy.Name", existingNetPol.Name)
		return ctrl.Result{}, err
	}

	// If the NetworkPolicy is not enabled, we delete it if it exists.
	if !unleash.Spec.NetworkPolicy.Enabled {
		if !apierrors.IsNotFound(err) {
			log.Info("Deleting NetworkPolicy", "NetworkPolicy.Namespace", existingNetPol.Namespace, "NetworkPolicy.Name", existingNetPol.Name)
			if err := r.Delete(ctx, existingNetPol); err != nil {
				log.Error(err, "Failed to delete NetworkPolicy for Unleash", "NetworkPolicy.Namespace", existingNetPol.Namespace, "NetworkPolicy.Name", existingNetPol.Name)
				return ctrl.Result{}, err
			}
		}

		return ctrl.Result{}, nil
	}

	// If the NetworkPolicy is enabled and does not exist, we create it.
	if err != nil && apierrors.IsNotFound(err) {
		log.Info("Creating NetworkPolicy", "NetworkPolicy.Namespace", newNetPol.Namespace, "NetworkPolicy.Name", newNetPol.Name)
		err = r.Create(ctx, newNetPol)
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// If the NetworkPolicy is enabled and exists, we update it if it is not up to date.
	if !equality.Semantic.DeepDerivative(newNetPol.Spec, existingNetPol.Spec) || !equality.Semantic.DeepEqual(newNetPol.ObjectMeta.Labels, existingNetPol.ObjectMeta.Labels) {
		log.Info("Updating NetworkPolicy", "NetworkPolicy.Namespace", existingNetPol.Namespace, "NetworkPolicy.Name", existingNetPol.Name)

		existingNetPol.Spec = newNetPol.Spec
		existingNetPol.ObjectMeta.Labels = newNetPol.ObjectMeta.Labels

		if err := r.Update(ctx, existingNetPol); err != nil {
			log.Error(err, "Failed to update NetworkPolicy", "NetworkPolicy.Namespace", existingNetPol.Namespace, "NetworkPolicy.Name", existingNetPol.Name)
			return ctrl.Result{}, err
		}

		return ctrl.Result{}, nil
	}

	return ctrl.Result{}, nil
}

// reconcileIngress will ensure that the required ingress is created
func (r *UnleashReconciler) reconcileIngress(ctx context.Context, unleash *unleashv1.Unleash, ingress *unleashv1.UnleashIngressConfig, nameSuffix string) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("unleash")

	newIngress, err := resources.IngressForUnleash(unleash, ingress, nameSuffix, r.Scheme)
	if err != nil {
		return ctrl.Result{}, err
	}

	existingIngress := &networkingv1.Ingress{}
	err = r.Get(ctx, unleash.NamespacedNameWithSuffix(nameSuffix), existingIngress)

	if err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to get Ingress for Unleash", "Ingress.Namespace", existingIngress.Namespace, "Ingress.Name", existingIngress.Name)
		return ctrl.Result{}, err
	}

	// If the ingress is not enabled, we delete the existing one if it exists.
	if !ingress.Enabled {
		if !apierrors.IsNotFound(err) {
			log.Info("Deleting Ingress", "Ingress.Namespace", existingIngress.Namespace, "Ingress.Name", existingIngress.Name)
			if err := r.Delete(ctx, existingIngress); err != nil {
				log.Error(err, "Failed to delete Ingress for Unleash", "Ingress.Namespace", existingIngress.Namespace, "Ingress.Name", existingIngress.Name)
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// If the ingress is enabled and does not exist, we create it.
	if err != nil && apierrors.IsNotFound(err) {
		log.Info("Creating Ingress", "Ingress.Namespace", newIngress.Namespace, "Ingress.Name", newIngress.Name)
		err = r.Create(ctx, newIngress)
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// If the ingress is enabled and exists, we update it if it has changed.
	if !equality.Semantic.DeepDerivative(newIngress.Spec, existingIngress.Spec) || !equality.Semantic.DeepEqual(newIngress.ObjectMeta.Labels, existingIngress.ObjectMeta.Labels) {
		log.Info("Updating Ingress", "Ingress.Namespace", existingIngress.Namespace, "Ingress.Name", existingIngress.Name)

		existingIngress.Spec = newIngress.Spec
		existingIngress.ObjectMeta.Labels = newIngress.ObjectMeta.Labels

		if err := r.Update(ctx, existingIngress); err != nil {
			return ctrl.Result{}, err
		}

		return ctrl.Result{}, nil
	}

	return ctrl.Result{}, nil
}

// reconcileIngresses will ensure that the required ingresses are created
func (r *UnleashReconciler) reconcileIngresses(ctx context.Context, unleash *unleashv1.Unleash) (ctrl.Result, error) {
	res, err := r.reconcileIngress(ctx, unleash, &unleash.Spec.WebIngress, "web")
	if err != nil || res.RequeueAfter > 0 {
		return res, err
	}

	res, err = r.reconcileIngress(ctx, unleash, &unleash.Spec.ApiIngress, "api")
	if err != nil || res.RequeueAfter > 0 {
		return res, err
	}

	return ctrl.Result{}, nil
}

// reconcileSecrets will ensure that the required secrets are created
func (r *UnleashReconciler) reconcileSecrets(ctx context.Context, unleash *unleashv1.Unleash) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("unleash")

	// Check if operator secret already exists, if not create a new one
	operatorSecret := &corev1.Secret{}
	err := r.Get(ctx, unleash.NamespacedOperatorSecretName(r.OperatorNamespace), operatorSecret)
	if err != nil && apierrors.IsNotFound(err) {
		adminKey, err := resources.GenerateAdminKey()
		if err != nil {
			return ctrl.Result{}, err
		}

		operatorSecret = resources.OperatorSecretForUnleash(unleash.GetName(), unleash.GetOperatorSecretName(), r.OperatorNamespace, adminKey, unleash.PublicApiURL())
		log.Info("Creating Operator Secret for Unleash", "Secret.Namespace", operatorSecret.Namespace, "Secret.Name", operatorSecret.Name)
		err = r.Create(ctx, operatorSecret)
		if err != nil {
			return ctrl.Result{}, err
		}
	} else if err != nil {
		return ctrl.Result{}, err
	} else {
		// The operator secret already exists. Its url is only written on the
		// initial create path, so if the API ingress host later changes the
		// stored url goes stale and permanently fails RemoteUnleash url
		// validation with a terminal error. Refresh it here.
		currentURL := unleash.PublicApiURL()
		// Only refresh when we have a real URL; never write an empty/placeholder url.
		if currentURL != "" && string(operatorSecret.Data[unleashv1.UnleashSecretServerURLKey]) != currentURL {
			// Patch only the url key to preserve the admin token.
			patch := client.MergeFrom(operatorSecret.DeepCopy())
			if operatorSecret.Data == nil {
				operatorSecret.Data = map[string][]byte{}
			}
			operatorSecret.Data[unleashv1.UnleashSecretServerURLKey] = []byte(currentURL)
			log.Info("Updating stale url in Operator Secret for Unleash", "Secret.Namespace", operatorSecret.Namespace, "Secret.Name", operatorSecret.Name)
			if err := r.Patch(ctx, operatorSecret, patch); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	adminKey := string(operatorSecret.Data[unleashv1.UnleashSecretTokenKey])
	if adminKey == "" {
		// StringData is write-only and is populated on a newly constructed secret
		// until a subsequent API read returns the normalized Data field.
		adminKey = operatorSecret.StringData[unleashv1.UnleashSecretTokenKey]
	}
	if adminKey == "" {
		err = fmt.Errorf("operator secret is empty for key %s", unleashv1.UnleashSecretTokenKey)
		log.Error(err, "Failed to get admin token secret", "Secret.Namespace", operatorSecret.Namespace, "Secret.Name", operatorSecret.Name, "Secret.Key", unleashv1.UnleashSecretTokenKey)

		return ctrl.Result{}, err
	}

	// Create instance secret if it doesn't already exist (Create+IgnoreAlreadyExists
	// avoids needing Get permission on secrets in the CR namespace)
	newInstanceSecret, err := resources.InstanceSecretForUnleash(unleash, r.Scheme, adminKey)
	if err != nil {
		return ctrl.Result{}, err
	}
	err = r.Create(ctx, newInstanceSecret)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	if err == nil {
		log.Info("Created Instance Secret for Unleash", "Secret.Namespace", newInstanceSecret.Namespace, "Secret.Name", newInstanceSecret.Name)
	}

	return ctrl.Result{}, nil
}

// reconcileDeployment will ensure that the required deployment is created
func (r *UnleashReconciler) reconcileDeployment(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("unleash")

	found := &appsv1.Deployment{}
	getErr := r.Get(ctx, types.NamespacedName{Name: unleash.Name, Namespace: unleash.Namespace}, found)
	isCreating := getErr != nil && apierrors.IsNotFound(getErr)

	// Determine the image to use based on priority
	var resolvedImage string

	// Priority 1: CustomImage always takes precedence (manual override)
	if unleash.Spec.CustomImage != "" {
		resolvedImage = unleash.Spec.CustomImage
		log.Info("Using custom image", "image", resolvedImage)

		// Clear any existing ReleaseChannel tracking when CustomImage takes precedence
		if unleash.Status.ResolvedReleaseChannelImage != "" || unleash.Status.ReleaseChannelName != "" {
			unleash.Status.ResolvedReleaseChannelImage = ""
			unleash.Status.ReleaseChannelName = ""
			if err := r.Status().Update(ctx, unleash); err != nil {
				if apierrors.IsConflict(err) {
					log.V(1).Info("Conflict clearing ReleaseChannel status, will retry with backoff", "Name", unleash.Name)
					return ctrl.Result{RequeueAfter: time.Millisecond * 50}, nil
				}
				log.Error(err, "Failed to clear ReleaseChannel status")
				return ctrl.Result{}, err
			}
		}
	} else if unleash.Spec.ReleaseChannel.Name != "" {
		// Priority 2: ReleaseChannel managed - PULL image from ReleaseChannel status
		pulledImage, _, err := resources.ResolveReleaseChannelImage(ctx, r.Client, unleash)
		if err != nil {
			log.Info("Waiting for ReleaseChannel to become available",
				"releaseChannel", unleash.Spec.ReleaseChannel.Name,
				"error", err.Error())
			// Don't return error - just requeue to retry later
			// This allows the controller to wait for ReleaseChannel creation
			return ctrl.Result{RequeueAfter: unleashControllerRequeueAfter}, nil
		}
		resolvedImage = pulledImage

		log.Info("Pulled image from ReleaseChannel", "pulledImage", pulledImage,
			"currentStatus", unleash.Status.ResolvedReleaseChannelImage,
			"releaseChannel", unleash.Spec.ReleaseChannel.Name)

		// Publish a new desired assignment and invalidate prior readiness in the
		// same status update. ReleaseChannel must never treat a ready old
		// Deployment as proof that this newly assigned image is ready.
		if unleash.Status.ResolvedReleaseChannelImage != resolvedImage ||
			unleash.Spec.ReleaseChannel.Name != unleash.Status.ReleaseChannelName {
			log.Info("Updating Unleash status with new resolved image",
				"oldImage", unleash.Status.ResolvedReleaseChannelImage,
				"newImage", resolvedImage)
			if err := r.markReleaseChannelAssignmentPending(ctx, unleash, reconciledGeneration, resolvedImage); err != nil {
				if errors.Is(err, errUnleashGenerationChanged) {
					return ctrl.Result{}, err
				}
				log.Error(err, "Failed to update Unleash status")
				return ctrl.Result{}, err
			}
			log.Info("Successfully updated Unleash status")
		}

		log.Info("Using ReleaseChannel managed image", "image", resolvedImage, "releaseChannel", unleash.Spec.ReleaseChannel.Name)
	} else {
		// Priority 3: No ReleaseChannel specified, use environment variable or default
		resolvedImage = r.getDefaultImage()
		log.Info("Using default image", "image", resolvedImage)

		// Clear any existing ReleaseChannel tracking when not using ReleaseChannel
		if unleash.Status.ResolvedReleaseChannelImage != "" || unleash.Status.ReleaseChannelName != "" {
			unleash.Status.ResolvedReleaseChannelImage = ""
			unleash.Status.ReleaseChannelName = ""
			if err := r.Status().Update(ctx, unleash); err != nil {
				if apierrors.IsConflict(err) {
					log.V(1).Info("Conflict clearing ReleaseChannel status, will retry with backoff", "Name", unleash.Name)
					return ctrl.Result{RequeueAfter: time.Millisecond * 50}, nil
				}
				log.Error(err, "Failed to clear ReleaseChannel status")
				return ctrl.Result{}, err
			}
		}
	}

	dep, err := resources.DeploymentForUnleashWithImage(unleash, r.Scheme, resolvedImage)
	if err != nil {
		return ctrl.Result{}, err
	}

	if isCreating {
		log.Info("Creating Deployment", "Deployment.Namespace", dep.Namespace, "Deployment.Name", dep.Name)
		if err = r.Create(ctx, dep); err != nil {
			log.Error(err, "Failed to create Deployment", "Deployment.Namespace", dep.Namespace, "Deployment.Name", dep.Name)
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: unleashDeploymentRequeueAfter}, nil
	} else if getErr != nil {
		log.Error(getErr, "Failed to get Deployment")
		return ctrl.Result{}, getErr
	} else if !equality.Semantic.DeepDerivative(dep.Spec, found.Spec) || !equality.Semantic.DeepEqual(dep.ObjectMeta.Labels, found.ObjectMeta.Labels) {
		log.Info("Updating Deployment", "Deployment.Namespace", dep.Namespace, "Deployment.Name", dep.Name)

		found.Spec = dep.Spec
		found.ObjectMeta.Labels = dep.ObjectMeta.Labels

		if err := r.Update(ctx, found); err != nil {
			log.Error(err, "Failed to update Deployment", "Deployment.Namespace", found.Namespace, "Deployment.Name", found.Name)
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: unleashDeploymentRequeueAfter}, nil
	} else {
		log.Info("Skip reconcile: Deployment already up to date", "Deployment.Namespace", found.Namespace, "Deployment.Name", found.Name)
		return ctrl.Result{}, nil
	}
}

// reconcileService will ensure that the Service for the Unleash instance is created
func (r *UnleashReconciler) reconcileService(ctx context.Context, unleash *unleashv1.Unleash) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("unleash")

	newSvc, err := resources.ServiceForUnleash(unleash, r.Scheme)
	if err != nil {
		return ctrl.Result{}, err
	}

	existingSvc := &corev1.Service{}
	err = r.Get(ctx, unleash.NamespacedName(), existingSvc)
	if err != nil && apierrors.IsNotFound(err) {
		log.Info("Creating Service", "Service.Namespace", newSvc.Namespace, "Service.Name", newSvc.Name)
		err = r.Create(ctx, newSvc)
		if err != nil {
			log.Error(err, "Failed to create new Service", "Service.Namespace", newSvc.Namespace, "Service.Name", newSvc.Name)
			return ctrl.Result{}, err
		}

		return ctrl.Result{}, nil
	} else if err != nil {
		return ctrl.Result{}, err
	} else if !equality.Semantic.DeepDerivative(newSvc.Spec, existingSvc.Spec) || !equality.Semantic.DeepEqual(newSvc.ObjectMeta.Labels, existingSvc.ObjectMeta.Labels) {
		log.Info("Updating Service", "Service.Namespace", existingSvc.Namespace, "Service.Name", existingSvc.Name)

		existingSvc.Spec = newSvc.Spec
		existingSvc.ObjectMeta.Labels = newSvc.ObjectMeta.Labels

		if err := r.Update(ctx, existingSvc); err != nil {
			log.Error(err, "Failed to update Service", "Service.Namespace", existingSvc.Namespace, "Service.Name", existingSvc.Name)
			return ctrl.Result{}, err
		}
	}

	log.Info("Skip reconcile: Service up to date", "Service.Namespace", existingSvc.Namespace, "Service.Name", existingSvc.Name)
	return ctrl.Result{}, nil
}

// testConnection tests the connection to the Unleash instance with a single attempt.
// On failure, the caller requeues with a delay instead of blocking the worker goroutine.
func (r *UnleashReconciler) testConnection(unleash resources.UnleashInstance, ctx context.Context, log logr.Logger) (*unleashclient.InstanceAdminStatsResult, error) {
	client, err := unleash.ApiClient(ctx, r.Client, r.OperatorNamespace)
	if err != nil {
		log.Error(err, "Failed to set up client for Unleash")
		return nil, err
	}

	stats, res, err := client.GetInstanceAdminStats(ctx)
	if err != nil {
		log.Error(err, "Failed to connect to Unleash instance", "url", unleash.URL())
		return nil, err
	}

	if res.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("authentication failed (HTTP 401) - admin token may not be initialized yet")
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected http status code %d", res.StatusCode)
	}

	log.Info("Successfully connected to Unleash instance")
	return stats, nil
}

// getDefaultImage returns the default image when no ReleaseChannel is specified
func (r *UnleashReconciler) getDefaultImage() string {
	// Use environment variable or default
	var imageEnvVar = "UNLEASH_IMAGE"
	image, found := os.LookupEnv(imageEnvVar)
	if !found || image == "" {
		// Use the same defaults as in the resources package
		image = "europe-north1-docker.pkg.dev/nais-io/nais/images/unleash-v4:v4.23.1"
	}
	return image
}

func (r *UnleashReconciler) updateStatusReconcileSuccess(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64) error {
	return r.updateStatus(ctx, unleash, reconciledGeneration, nil, metav1.Condition{
		Type:    unleashv1.UnleashStatusConditionTypeReconciled,
		Status:  metav1.ConditionTrue,
		Reason:  "Reconciling",
		Message: "Reconciled successfully",
	})
}

func (r *UnleashReconciler) updateStatusReconcileProgressing(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64) error {
	return r.updateStatus(ctx, unleash, reconciledGeneration, nil, metav1.Condition{
		Type:    unleashv1.UnleashStatusConditionTypeReconciled,
		Status:  metav1.ConditionUnknown,
		Reason:  "DeploymentProgressing",
		Message: "Waiting for the current Deployment generation to become available",
	})
}

func (r *UnleashReconciler) markReleaseChannelAssignmentPending(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64, image string) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh := &unleashv1.Unleash{}
		if err := r.Get(ctx, unleash.NamespacedName(), fresh); err != nil {
			return err
		}
		if fresh.Generation != reconciledGeneration {
			return fmt.Errorf("%w: reconciled generation %d, current generation %d", errUnleashGenerationChanged, reconciledGeneration, fresh.Generation)
		}

		fresh.Status.ResolvedReleaseChannelImage = image
		fresh.Status.ReleaseChannelName = fresh.Spec.ReleaseChannel.Name
		fresh.Status.Reconciled = false
		fresh.Status.Connected = false
		meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type:               unleashv1.UnleashStatusConditionTypeReconciled,
			Status:             metav1.ConditionUnknown,
			ObservedGeneration: reconciledGeneration,
			Reason:             "DeploymentProgressing",
			Message:            "Waiting for the current Deployment generation to become available",
		})
		meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type:               unleashv1.UnleashStatusConditionTypeConnected,
			Status:             metav1.ConditionUnknown,
			ObservedGeneration: reconciledGeneration,
			Reason:             "DeploymentProgressing",
			Message:            "Waiting for the current Deployment generation to become available",
		})

		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		*unleash = *fresh
		return nil
	})
}

func (r *UnleashReconciler) updateStatusDeploymentFailed(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64, err error, message string) error {
	log.FromContext(ctx).WithName("unleash").Error(err, message)
	return r.updateStatus(ctx, unleash, reconciledGeneration, nil, metav1.Condition{
		Type:    unleashv1.UnleashStatusConditionTypeReconciled,
		Status:  metav1.ConditionFalse,
		Reason:  "Failed",
		Message: message,
	})
}

func (r *UnleashReconciler) updateStatusReconcileFailed(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64, err error, message string) error {
	log := log.FromContext(ctx).WithName("unleash")

	if verr, ok := err.(*resources.ValidationError); ok {
		message = fmt.Sprintf("%s: %s", message, verr.Error())
	}

	log.Error(err, message)
	return r.updateStatus(ctx, unleash, reconciledGeneration, nil, metav1.Condition{
		Type:    unleashv1.UnleashStatusConditionTypeReconciled,
		Status:  metav1.ConditionFalse,
		Reason:  "Reconciling",
		Message: message,
	})
}

func (r *UnleashReconciler) updateStatusConnectionSuccess(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64, stats *unleashclient.InstanceAdminStatsResult) error {
	return r.updateStatus(ctx, unleash, reconciledGeneration, stats, metav1.Condition{
		Type:    unleashv1.UnleashStatusConditionTypeConnected,
		Status:  metav1.ConditionTrue,
		Reason:  "Reconciling",
		Message: "Successfully connected to Unleash instance",
	})
}

func (r *UnleashReconciler) updateStatusConnectionFailed(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64, err error, message string) error {
	log := log.FromContext(ctx).WithName("unleash")

	log.Error(err, fmt.Sprintf("%s for Unleash", message))
	return r.updateStatus(ctx, unleash, reconciledGeneration, nil, metav1.Condition{
		Type:    unleashv1.UnleashStatusConditionTypeConnected,
		Status:  metav1.ConditionFalse,
		Reason:  "Reconciling",
		Message: message,
	})
}

func (r *UnleashReconciler) updateStatus(ctx context.Context, unleash *unleashv1.Unleash, reconciledGeneration int64, stats *unleashclient.InstanceAdminStatsResult, status metav1.Condition) error {
	log := log.FromContext(ctx).WithName("unleash")
	status.ObservedGeneration = reconciledGeneration

	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh := &unleashv1.Unleash{}
		if err := r.Get(ctx, types.NamespacedName{Name: unleash.Name, Namespace: unleash.Namespace}, fresh); err != nil {
			return err
		}
		if status.Status == metav1.ConditionTrue && fresh.Generation != reconciledGeneration {
			return fmt.Errorf("%w: reconciled generation %d, current generation %d", errUnleashGenerationChanged, reconciledGeneration, fresh.Generation)
		}

		switch status.Type {
		case unleashv1.UnleashStatusConditionTypeReconciled:
			fresh.Status.Reconciled = status.Status == metav1.ConditionTrue
		case unleashv1.UnleashStatusConditionTypeConnected:
			fresh.Status.Connected = status.Status == metav1.ConditionTrue
		}

		if stats != nil {
			if stats.VersionEnterprise != "" {
				fresh.Status.Version = stats.VersionEnterprise
			} else if stats.VersionOSS != "" {
				fresh.Status.Version = stats.VersionOSS
			}
		}

		meta.SetStatusCondition(&fresh.Status.Conditions, status)
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		*unleash = *fresh
		return nil
	})

	if err != nil {
		if errors.Is(err, errUnleashGenerationChanged) {
			return err
		}
		log.Error(err, "Failed to update status for Unleash")
		return err
	}

	setUnleashStatusMetric(unleash, status.Type, promGaugeValueForStatus(status.Status))

	return nil
}

func setUnleashStatusMetric(unleash *unleashv1.Unleash, conditionType string, val float64) {
	version := unleash.Status.Version
	if version == "" {
		version = "unknown"
	}
	releaseChannel := unleash.Spec.ReleaseChannel.Name
	if releaseChannel == "" {
		releaseChannel = "none"
	}

	// Delete stale metrics with old label values (version/release_channel can change)
	// before setting new ones to prevent alerts from matching outdated time series.
	unleashStatus.DeletePartialMatch(prometheus.Labels{"namespace": unleash.Namespace, "name": unleash.Name, "status": conditionType})
	unleashStatus.WithLabelValues(unleash.Namespace, unleash.Name, conditionType, version, releaseChannel).Set(val)
}

// SetupWithManager sets up the controller with the Manager.
func (r *UnleashReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(
			&unleashv1.Unleash{},
			builder.WithPredicates(predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.LabelChangedPredicate{},
			)),
		).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 4, // Process multiple instances in parallel
		}).
		// Deployment status changes are the primary signal that an assigned
		// image is ready. Owning the Deployment avoids blocking a worker while
		// polling it for up to five minutes.
		Owns(&appsv1.Deployment{}).
		// Watch ReleaseChannel changes to trigger Unleash reconciliation when InstanceImages changes
		Watches(
			&unleashv1.ReleaseChannel{},
			handler.EnqueueRequestsFromMapFunc(r.findUnleashesForReleaseChannel),
			// Only react to status updates (InstanceImages changes)
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(_ event.CreateEvent) bool {
					// Don't trigger on create - Unleash already gets reconciled on its own create
					return false
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					oldRC, ok := e.ObjectOld.(*unleashv1.ReleaseChannel)
					if !ok {
						return false
					}
					newRC, ok := e.ObjectNew.(*unleashv1.ReleaseChannel)
					if !ok {
						return false
					}
					// Trigger if InstanceImages changed or Image spec changed
					if !equality.Semantic.DeepEqual(oldRC.Status.InstanceImages, newRC.Status.InstanceImages) {
						return true
					}
					if oldRC.Spec.Image != newRC.Spec.Image {
						return true
					}
					return false
				},
				DeleteFunc: func(_ event.DeleteEvent) bool {
					// Trigger on delete so Unleash can fall back to default image
					return true
				},
				GenericFunc: func(_ event.GenericEvent) bool {
					return false
				},
			}),
		).
		Complete(r)
}

// findUnleashesForReleaseChannel returns reconcile requests for all Unleash instances
// that reference the given ReleaseChannel
func (r *UnleashReconciler) findUnleashesForReleaseChannel(ctx context.Context, obj client.Object) []reconcile.Request {
	releaseChannel, ok := obj.(*unleashv1.ReleaseChannel)
	if !ok {
		return nil
	}

	// List all Unleash instances in the same namespace
	unleashList := &unleashv1.UnleashList{}
	if err := r.Client.List(ctx, unleashList, client.InNamespace(releaseChannel.Namespace)); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, unleash := range unleashList.Items {
		// Only include Unleash instances that reference this ReleaseChannel
		if unleash.Spec.ReleaseChannel.Name == releaseChannel.Name {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      unleash.Name,
					Namespace: unleash.Namespace,
				},
			})
		}
	}
	return requests
}
