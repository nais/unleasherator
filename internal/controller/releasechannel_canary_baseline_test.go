package controller

import (
	"context"
	"testing"

	unleashv1 "github.com/nais/unleasherator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const canaryRunsImage = "europe-north1-docker.pkg.dev/nais-io/nais/images/unleash-v7:v7-7.5.2-c0ffee1"

func canaryRunning(name, image string) unleashv1.Unleash {
	instance := instanceRunning(name, image)
	instance.Labels = map[string]string{"canary": "true"}
	return instance
}

// canaryFixture is a canary channel targeting newerImage, with the given status.
func canaryFixture(t *testing.T, status unleashv1.ReleaseChannelStatus, instances ...unleashv1.Unleash) (*ReleaseChannelReconciler, func() *unleashv1.ReleaseChannel) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec: unleashv1.ReleaseChannelSpec{
			Image: unleashv1.UnleashImage(newerImage),
			Strategy: unleashv1.ReleaseChannelStrategy{
				Canary: unleashv1.ReleaseChannelCanary{
					Enabled:       true,
					LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}},
				},
			},
		},
		Status: status,
	}
	objects := []client.Object{releaseChannel}
	for i := range instances {
		objects = append(objects, &instances[i])
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(releaseChannel).
		Build()

	reload := func() *unleashv1.ReleaseChannel {
		fresh := &unleashv1.ReleaseChannel{}
		require.NoError(t, fakeClient.Get(context.Background(), releaseChannel.NamespacedName(), fresh))
		return fresh
	}
	return &ReleaseChannelReconciler{Client: fakeClient, Scheme: scheme, Recorder: record.NewFakeRecorder(20)}, reload
}

func TestCanaryRolloutIgnoresStaleBaseline(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseIdle, PreviousImage: olderImage},
		instanceRunning("a", deployedImage),
		instanceRunning("b", deployedImage),
		canaryRunning("c", canaryRunsImage),
	)
	log := ctrl.Log.WithName("test")

	_, err := reconciler.executeIdlePhase(context.Background(), reload(), log)
	require.NoError(t, err)
	require.Equal(t, unleashv1.ReleaseChannelPhaseCanary, reload().Status.Phase)

	_, err = reconciler.executeCanaryPhase(context.Background(), reload(), log)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"a": deployedImage, "b": deployedImage, "c": newerImage}, reload().Status.InstanceImages)
	assert.Empty(t, reload().Status.PreviousImage)
}

func TestCanaryPhaseKeepsNonCanaryImage(t *testing.T) {
	tests := []struct {
		name          string
		previousImage string
		assigned      map[string]string
		running       string
		expected      string
	}{
		{name: "stale baseline", previousImage: olderImage, running: deployedImage, expected: deployedImage},
		{name: "no baseline", running: deployedImage, expected: deployedImage},
		{name: "assignment from an interrupted batch", previousImage: deployedImage, assigned: map[string]string{"a": newerImage}, running: deployedImage, expected: deployedImage},
		{name: "former canary already on the target", previousImage: deployedImage, assigned: map[string]string{"a": newerImage}, running: newerImage, expected: newerImage},
		{name: "instance status lost", previousImage: olderImage, assigned: map[string]string{"a": deployedImage}, expected: deployedImage},
		{name: "new instance with a baseline", previousImage: deployedImage, expected: deployedImage},
		{name: "new instance without a baseline waits for rolling", expected: ""},
		{name: "pending rollback assignment", previousImage: olderImage, assigned: map[string]string{"a": olderImage}, running: canaryRunsImage, expected: olderImage},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reconciler, reload := canaryFixture(t,
				unleashv1.ReleaseChannelStatus{
					Phase:          unleashv1.ReleaseChannelPhaseCanary,
					PreviousImage:  tt.previousImage,
					InstanceImages: tt.assigned,
				},
				instanceRunning("a", tt.running),
				instanceRunning("b", deployedImage),
				canaryRunning("c", canaryRunsImage),
			)

			_, err := reconciler.executeCanaryPhase(context.Background(), reload(), ctrl.Log.WithName("test"))
			require.NoError(t, err)

			assert.Equal(t, tt.expected, reload().Status.InstanceImages["a"])
			assert.Equal(t, newerImage, reload().Status.InstanceImages["c"])
		})
	}
}

func TestIdlePhaseClearsOnlyStaleBaseline(t *testing.T) {
	tests := []struct {
		name      string
		assigned  map[string]string
		instances []unleashv1.Unleash
		expected  string
	}{
		{
			name:      "no instance runs it",
			instances: []unleashv1.Unleash{instanceRunning("a", deployedImage), canaryRunning("c", canaryRunsImage)},
			expected:  "",
		},
		{
			name:      "restarted rollout still has instances on it",
			instances: []unleashv1.Unleash{instanceRunning("a", olderImage), canaryRunning("c", newerImage)},
			expected:  olderImage,
		},
		{
			name:      "new image after a failed canary still has instances on it",
			instances: []unleashv1.Unleash{instanceRunning("a", olderImage), canaryRunning("c", canaryRunsImage)},
			expected:  olderImage,
		},
		{
			name:      "instance status lost, assigned another image",
			assigned:  map[string]string{"a": deployedImage, "c": deployedImage},
			instances: []unleashv1.Unleash{instanceRunning("a", ""), canaryRunning("c", "")},
			expected:  "",
		},
		{
			name:      "instance status lost, still assigned it",
			assigned:  map[string]string{"a": olderImage, "c": newerImage},
			instances: []unleashv1.Unleash{instanceRunning("a", ""), canaryRunning("c", "")},
			expected:  olderImage,
		},
		{
			name:      "new instance joins a fleet that finished the rollout",
			assigned:  map[string]string{"a": newerImage, "c": newerImage},
			instances: []unleashv1.Unleash{instanceRunning("a", newerImage), canaryRunning("c", newerImage), instanceRunning("new", "")},
			expected:  newerImage,
		},
		{
			name:      "uniform fleet replaces it",
			instances: []unleashv1.Unleash{instanceRunning("a", deployedImage), canaryRunning("c", deployedImage)},
			expected:  deployedImage,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reconciler, reload := canaryFixture(t,
				unleashv1.ReleaseChannelStatus{
					Phase:          unleashv1.ReleaseChannelPhaseIdle,
					PreviousImage:  olderImage,
					InstanceImages: tt.assigned,
				},
				tt.instances...,
			)

			_, err := reconciler.executeIdlePhase(context.Background(), reload(), ctrl.Log.WithName("test"))
			require.NoError(t, err)

			require.Equal(t, unleashv1.ReleaseChannelPhaseCanary, reload().Status.Phase)
			assert.Equal(t, tt.expected, reload().Status.PreviousImage)
		})
	}
}

func TestIdlePhaseKeepsBaselineWhenRestartedRolloutIsOnTarget(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseIdle, PreviousImage: olderImage, RetryCount: 1},
		instanceRunning("a", newerImage),
		canaryRunning("c", newerImage),
	)

	_, err := reconciler.executeIdlePhase(context.Background(), reload(), ctrl.Log.WithName("test"))
	require.NoError(t, err)

	assert.Equal(t, olderImage, reload().Status.PreviousImage)
}

func TestCanaryFirstDeployAssignsEveryInstance(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseCanary},
		instanceRunning("a", ""),
		canaryRunning("c", ""),
	)

	_, err := reconciler.executeCanaryPhase(context.Background(), reload(), ctrl.Log.WithName("test"))
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"a": newerImage, "c": newerImage}, reload().Status.InstanceImages)
}

func TestHeldInstanceDoesNotStallCanaryAndGetsTargetInRolling(t *testing.T) {
	ready := func(instance unleashv1.Unleash) unleashv1.Unleash {
		for _, conditionType := range []string{unleashv1.UnleashStatusConditionTypeReconciled, unleashv1.UnleashStatusConditionTypeConnected} {
			instance.Status.Conditions = append(instance.Status.Conditions, metav1.Condition{Type: conditionType, Status: metav1.ConditionTrue})
		}
		return instance
	}
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseCanary},
		ready(instanceRunning("b", newerImage)),
		ready(canaryRunning("c", newerImage)),
		instanceRunning("new", ""),
	)
	log := ctrl.Log.WithName("test")

	_, err := reconciler.executeCanaryPhase(context.Background(), reload(), log)
	require.NoError(t, err)
	require.Equal(t, unleashv1.ReleaseChannelPhaseRolling, reload().Status.Phase)
	require.NotContains(t, reload().Status.InstanceImages, "new")

	_, err = reconciler.executeRollingPhase(context.Background(), reload(), log)
	require.NoError(t, err)
	assert.Equal(t, newerImage, reload().Status.InstanceImages["new"])
}

func TestNewCanaryInstanceGetsTargetDuringCanary(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseCanary},
		instanceRunning("a", deployedImage),
		instanceRunning("b", canaryRunsImage),
		canaryRunning("c", ""),
	)

	_, err := reconciler.executeCanaryPhase(context.Background(), reload(), ctrl.Log.WithName("test"))
	require.NoError(t, err)

	assert.Equal(t, newerImage, reload().Status.InstanceImages["c"])
}

func TestStaleCanaryPassDoesNotOpenRollingBatch(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseCanary, PreviousImage: deployedImage},
		instanceRunning("a", deployedImage),
		canaryRunning("c", newerImage),
	)
	// The channel moves to Rolling while a pass that still read Canary assigns images.
	moved := false
	reconciler.Client = interceptor.NewClient(reconciler.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !moved {
				moved = true
				live := reload()
				live.Status.Phase = unleashv1.ReleaseChannelPhaseRolling
				require.NoError(t, c.Status().Update(ctx, live))
				return apierrors.NewConflict(schema.GroupResource{Resource: "releasechannels"}, obj.GetName(), nil)
			}
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	})
	log := ctrl.Log.WithName("test")

	_, err := reconciler.executeCanaryPhase(context.Background(), reload(), log)
	require.True(t, apierrors.IsConflict(err), "the pass must be requeued, got %v", err)
	require.Nil(t, reload().Status.ActiveBatch)

	_, err = reconciler.executeRollingPhase(context.Background(), reload(), log)
	require.NoError(t, err)
	assert.Equal(t, newerImage, reload().Status.InstanceImages["a"])
}

func TestNewRolloutKeepsPendingRollbackBaseline(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{
			Phase:          unleashv1.ReleaseChannelPhaseIdle,
			PreviousImage:  olderImage,
			InstanceImages: map[string]string{"a": olderImage, "c": olderImage},
		},
		instanceRunning("a", canaryRunsImage),
		canaryRunning("c", canaryRunsImage),
	)
	log := ctrl.Log.WithName("test")

	_, err := reconciler.executeIdlePhase(context.Background(), reload(), log)
	require.NoError(t, err)
	require.Equal(t, unleashv1.ReleaseChannelPhaseCanary, reload().Status.Phase)
	_, err = reconciler.executeCanaryPhase(context.Background(), reload(), log)
	require.NoError(t, err)

	assert.Equal(t, olderImage, reload().Status.PreviousImage)
	assert.Equal(t, olderImage, reload().Status.InstanceImages["a"])
	assert.Equal(t, newerImage, reload().Status.InstanceImages["c"])
}

func TestStaleCanaryPassIsRefusedAfterBaselineCapture(t *testing.T) {
	reconciler, reload := canaryFixture(t,
		unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseCanary},
		instanceRunning("a", deployedImage),
		canaryRunning("c", deployedImage),
	)
	stale := reload()
	live := reload()
	live.Status.Phase = unleashv1.ReleaseChannelPhaseRolling
	require.NoError(t, reconciler.Status().Update(context.Background(), live))

	// Capturing the baseline refreshes the stale channel to Rolling before images are assigned.
	_, err := reconciler.executeCanaryPhase(context.Background(), stale, ctrl.Log.WithName("test"))
	require.True(t, apierrors.IsConflict(err), "the pass must be requeued, got %v", err)

	require.Equal(t, deployedImage, reload().Status.PreviousImage)
	assert.Nil(t, reload().Status.ActiveBatch)
	assert.Empty(t, reload().Status.InstanceImages)
}
