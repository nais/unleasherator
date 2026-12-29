package controller

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	unleashv1 "github.com/nais/unleasherator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGetExpectedImageForInstance(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	tests := []struct {
		name                 string
		instance             *unleashv1.Unleash
		targetImage          string
		releaseChannel       *unleashv1.ReleaseChannel
		expectedImage        string
		releaseChannelExists bool
	}{
		{
			name: "no release channel label - returns target image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-unleash",
					Namespace: "default",
					Labels:    map[string]string{},
				},
				Spec: unleashv1.UnleashSpec{
					// No ReleaseChannel specified
				},
			},
			targetImage:   "test:v2",
			expectedImage: "test:v2",
		},
		{
			name: "release channel not found - returns target image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-unleash",
					Namespace: "default",
					Labels: map[string]string{
						"release-channel": "nonexistent-channel",
					},
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "nonexistent-channel",
					},
				},
			},
			targetImage:          "test:v2",
			expectedImage:        "test:v2",
			releaseChannelExists: false,
		},
		{
			name: "no rollout in progress - returns target image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-unleash",
					Namespace: "default",
					Labels: map[string]string{
						"release-channel": "test-channel",
					},
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-channel",
					},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:         unleashv1.ReleaseChannelPhaseIdle,
					PreviousImage: "", // No previous image means no rollout
				},
			},
			expectedImage:        "test:v2",
			releaseChannelExists: true,
		},
		{
			name: "canary phase - canary instance gets target image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "canary-unleash",
					Namespace: "default",
					Labels: map[string]string{
						"release-channel": "test-channel",
						"stage":           "canary", // Matches canary selector
					},
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-channel",
					},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: true,
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"stage": "canary",
								},
							},
						},
					},
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:         unleashv1.ReleaseChannelPhaseCanary,
					PreviousImage: "test:v1",
				},
			},
			expectedImage:        "test:v2",
			releaseChannelExists: true,
		},
		{
			name: "canary phase - production instance gets previous image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "production-unleash",
					Namespace: "default",
					Labels: map[string]string{
						"release-channel": "test-channel",
						"stage":           "production", // Does not match canary selector
					},
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-channel",
					},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: true,
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"stage": "canary",
								},
							},
						},
					},
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:         unleashv1.ReleaseChannelPhaseCanary,
					PreviousImage: "test:v1",
				},
			},
			expectedImage:        "test:v1",
			releaseChannelExists: true,
		},
		{
			name: "rolling phase - all instances get target image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "production-unleash",
					Namespace: "default",
					Labels: map[string]string{
						"release-channel": "test-channel",
						"stage":           "production",
					},
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-channel",
					},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: true,
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"stage": "canary",
								},
							},
						},
					},
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:         unleashv1.ReleaseChannelPhaseRolling,
					PreviousImage: "test:v1",
				},
			},
			expectedImage:        "test:v2",
			releaseChannelExists: true,
		},
		{
			name: "rollback phase - all instances get previous image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-unleash",
					Namespace: "default",
					Labels: map[string]string{
						"release-channel": "test-channel",
					},
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-channel",
					},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:         unleashv1.ReleaseChannelPhaseRollingBack,
					PreviousImage: "test:v1",
				},
			},
			expectedImage:        "test:v1",
			releaseChannelExists: true,
		},
		{
			name: "rollback phase - explicit rollback image overrides previous image",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-unleash",
					Namespace: "default",
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-channel",
					},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
					Rollback: unleashv1.RollbackConfig{
						PreviousImage: "test:v1.5",
					},
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:         unleashv1.ReleaseChannelPhaseRollingBack,
					PreviousImage: "test:v1",
				},
			},
			expectedImage:        "test:v1.5",
			releaseChannelExists: true,
		},
		{
			name: "rollback phase takes precedence over break glass",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{Name: "test-unleash", Namespace: "default"},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: "test-channel"},
				},
			},
			targetImage: "test:v2",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{Name: "test-channel", Namespace: "default"},
				Spec: unleashv1.ReleaseChannelSpec{
					Image:           "test:v2",
					BreakGlassImage: "test:v2",
					Rollback:        unleashv1.RollbackConfig{PreviousImage: "test:v1.5"},
				},
				Status: unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseRollingBack},
			},
			expectedImage:        "test:v1.5",
			releaseChannelExists: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []runtime.Object
			if tt.releaseChannelExists && tt.releaseChannel != nil {
				objects = append(objects, tt.releaseChannel)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithRuntimeObjects(objects...).
				Build()

			reconciler := &ReleaseChannelReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: &record.FakeRecorder{},
			}

			result := reconciler.getExpectedImageForInstance(context.Background(), tt.instance, tt.targetImage)
			assert.Equal(t, tt.expectedImage, result)
		})
	}
}

func TestGetCanaryInstances(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	reconciler := &ReleaseChannelReconciler{
		Scheme:   scheme,
		Recorder: &record.FakeRecorder{},
	}

	tests := []struct {
		name           string
		instances      []unleashv1.Unleash
		releaseChannel *unleashv1.ReleaseChannel
		expectedCount  int
		expectedNames  []string
	}{
		{
			name:      "canary disabled - returns empty",
			instances: []unleashv1.Unleash{},
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: false,
						},
					},
				},
			},
			expectedCount: 0,
			expectedNames: []string{},
		},
		{
			name: "canary enabled - filters by label selector",
			instances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "canary-instance",
						Labels: map[string]string{
							"stage": "canary",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "production-instance",
						Labels: map[string]string{
							"stage": "production",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "another-canary-instance",
						Labels: map[string]string{
							"stage": "canary",
						},
					},
				},
			},
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: true,
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"stage": "canary",
								},
							},
						},
					},
				},
			},
			expectedCount: 2,
			expectedNames: []string{"canary-instance", "another-canary-instance"},
		},
		{
			name: "no instances match selector",
			instances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "production-instance",
						Labels: map[string]string{
							"stage": "production",
						},
					},
				},
			},
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: true,
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"stage": "canary",
								},
							},
						},
					},
				},
			},
			expectedCount: 0,
			expectedNames: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reconciler.getCanaryInstances(tt.instances, tt.releaseChannel)

			assert.Equal(t, tt.expectedCount, len(result))

			if tt.expectedCount > 0 {
				actualNames := make([]string, len(result))
				for i, instance := range result {
					actualNames[i] = instance.Name
				}
				assert.ElementsMatch(t, tt.expectedNames, actualNames)
			}
		})
	}
}

func TestGetInstancesToUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	reconciler := &ReleaseChannelReconciler{
		Scheme:   scheme,
		Recorder: &record.FakeRecorder{},
	}

	tests := []struct {
		name           string
		instances      []unleashv1.Unleash
		releaseChannel *unleashv1.ReleaseChannel
		expectedCount  int
		expectedNames  []string
	}{
		{
			name: "all instances up to date",
			instances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "instance1"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "instance2"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2",
					},
				},
			},
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
				},
			},
			expectedCount: 0,
			expectedNames: []string{},
		},
		{
			name: "some instances need updates",
			instances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "outdated-instance1"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "up-to-date-instance"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "outdated-instance2"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v1",
					},
				},
			},
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
				},
			},
			expectedCount: 2,
			expectedNames: []string{"outdated-instance1", "outdated-instance2"},
		},
		{
			name: "empty resolved image needs update",
			instances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "unresolved-instance"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "",
					},
				},
			},
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v1",
				},
			},
			expectedCount: 1,
			expectedNames: []string{"unresolved-instance"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reconciler.getInstancesToUpdate(tt.instances, tt.releaseChannel)

			assert.Equal(t, tt.expectedCount, len(result))

			if tt.expectedCount > 0 {
				actualNames := make([]string, len(result))
				for i, instance := range result {
					actualNames[i] = instance.Name
				}
				assert.ElementsMatch(t, tt.expectedNames, actualNames)
			}
		})
	}
}

func TestDeployToInstancesPersistsActiveBatch(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec: unleashv1.ReleaseChannelSpec{
			Image: "test:v2",
		},
		Status: unleashv1.ReleaseChannelStatus{
			Phase: unleashv1.ReleaseChannelPhaseRolling,
		},
	}
	instance := unleashv1.Unleash{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-1", Namespace: "default"},
		Spec: unleashv1.UnleashSpec{
			ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: releaseChannel.Name},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(releaseChannel).
		WithStatusSubresource(releaseChannel).
		Build()
	reconciler := &ReleaseChannelReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(10),
	}

	_, err := reconciler.deployToInstances(context.Background(), releaseChannel, releaseChannel.Spec.Image, releaseChannel.Status.Phase, []unleashv1.Unleash{instance}, ctrl.Log.WithName("test"))
	require.NoError(t, err)

	updated := &unleashv1.ReleaseChannel{}
	require.NoError(t, fakeClient.Get(context.Background(), releaseChannel.NamespacedName(), updated))
	require.NotNil(t, updated.Status.ActiveBatch)
	assert.Equal(t, []string{instance.Name}, updated.Status.ActiveBatch.InstanceNames)
	assert.Equal(t, "test:v2", updated.Status.ActiveBatch.TargetImage)
	assert.Equal(t, "test:v2", updated.Status.InstanceImages[instance.Name])
}

func TestDeployToInstancesAbortsWhenImageChangesDuringRetry(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec:       unleashv1.ReleaseChannelSpec{Image: "test:v1"},
		Status:     unleashv1.ReleaseChannelStatus{Phase: unleashv1.ReleaseChannelPhaseRolling},
	}
	instance := unleashv1.Unleash{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-1", Namespace: "default"},
		Spec: unleashv1.UnleashSpec{
			ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: releaseChannel.Name},
		},
	}

	raced := false
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(releaseChannel).
		WithStatusSubresource(releaseChannel).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if !raced {
					raced = true
					current := &unleashv1.ReleaseChannel{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
						return err
					}
					current.Spec.Image = "test:v2"
					if err := c.Update(ctx, current); err != nil {
						return err
					}
				}
				// obj is now stale, so the first attempt gets a real conflict.
				return c.SubResource(subResource).Update(ctx, obj, opts...)
			},
		}).
		Build()
	reconciler := &ReleaseChannelReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(10),
	}

	_, err := reconciler.deployToInstances(context.Background(), releaseChannel, releaseChannel.Spec.Image, releaseChannel.Status.Phase, []unleashv1.Unleash{instance}, ctrl.Log.WithName("test"))
	require.True(t, raced, "the interceptor must have fired, otherwise the race was never exercised")
	assert.True(t, apierrors.IsConflict(err), "callers requeue only on conflict, got: %v", err)

	updated := &unleashv1.ReleaseChannel{}
	require.NoError(t, fakeClient.Get(context.Background(), releaseChannel.NamespacedName(), updated))
	assert.Equal(t, "test:v2", string(updated.Spec.Image))
	assert.Nil(t, updated.Status.ActiveBatch)
	assert.Empty(t, updated.Status.InstanceImages)
}

func TestRecoverActiveBatchFromExistingImageAssignments(t *testing.T) {
	startTime := metav1.NewTime(time.Now().Add(-time.Minute))
	releaseChannel := &unleashv1.ReleaseChannel{
		Spec: unleashv1.ReleaseChannelSpec{Image: "test:v2"},
		Status: unleashv1.ReleaseChannelStatus{
			StartTime: &startTime,
			InstanceImages: map[string]string{
				"assigned-but-unready": "test:v2",
				"not-assigned":         "test:v1",
			},
		},
	}
	instances := []unleashv1.Unleash{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "assigned-but-unready"},
			Status: unleashv1.UnleashStatus{
				ResolvedReleaseChannelImage: "test:v2",
				Conditions: []metav1.Condition{
					{Type: unleashv1.UnleashStatusConditionTypeReconciled, Status: metav1.ConditionTrue},
					{Type: unleashv1.UnleashStatusConditionTypeConnected, Status: metav1.ConditionFalse},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "not-assigned"},
			Status: unleashv1.UnleashStatus{
				ResolvedReleaseChannelImage: "test:v1",
			},
		},
	}

	batch := recoverActiveBatch(instances, releaseChannel)
	require.NotNil(t, batch)
	assert.Equal(t, []string{"assigned-but-unready"}, batch.InstanceNames)
	assert.Equal(t, "test:v2", batch.TargetImage)
	assert.Equal(t, startTime, batch.StartTime)
}

func TestExecuteRollingPhaseWaitsForActiveBatchConnectivity(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec: unleashv1.ReleaseChannelSpec{
			Image: "test:v2",
			Strategy: unleashv1.ReleaseChannelStrategy{
				MaxParallel: 1,
			},
		},
		Status: unleashv1.ReleaseChannelStatus{
			Phase: unleashv1.ReleaseChannelPhaseRolling,
			InstanceImages: map[string]string{
				"instance-1": "test:v2",
				"instance-2": "test:v1",
			},
			ActiveBatch: &unleashv1.ReleaseChannelActiveBatch{
				InstanceNames: []string{"instance-1"},
				TargetImage:   "test:v2",
				StartTime:     metav1.Now(),
			},
		},
	}
	instance1 := &unleashv1.Unleash{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-1", Namespace: "default"},
		Spec: unleashv1.UnleashSpec{
			ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: releaseChannel.Name},
		},
		Status: unleashv1.UnleashStatus{
			ResolvedReleaseChannelImage: "test:v2",
			Conditions: []metav1.Condition{
				{Type: unleashv1.UnleashStatusConditionTypeReconciled, Status: metav1.ConditionTrue},
				{Type: unleashv1.UnleashStatusConditionTypeConnected, Status: metav1.ConditionFalse},
			},
		},
	}
	instance2 := &unleashv1.Unleash{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-2", Namespace: "default"},
		Spec: unleashv1.UnleashSpec{
			ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: releaseChannel.Name},
		},
		Status: unleashv1.UnleashStatus{
			ResolvedReleaseChannelImage: "test:v1",
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(releaseChannel, instance1, instance2).
		WithStatusSubresource(releaseChannel).
		Build()
	reconciler := &ReleaseChannelReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(10),
	}

	result, err := reconciler.executeRollingPhase(context.Background(), releaseChannel, ctrl.Log.WithName("test"))
	require.NoError(t, err)
	assert.Positive(t, result.RequeueAfter)

	updated := &unleashv1.ReleaseChannel{}
	require.NoError(t, fakeClient.Get(context.Background(), releaseChannel.NamespacedName(), updated))
	require.NotNil(t, updated.Status.ActiveBatch)
	assert.Equal(t, []string{"instance-1"}, updated.Status.ActiveBatch.InstanceNames)
	assert.Equal(t, unleashv1.ReleaseChannelPhaseRolling, updated.Status.Phase)
	assert.Equal(t, "test:v1", updated.Status.InstanceImages["instance-2"])
}

func TestExecuteRollingPhaseClearsActiveBatchOnHealthFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec: unleashv1.ReleaseChannelSpec{
			Image: "test:v2",
			HealthChecks: unleashv1.HealthCheckConfig{
				Enabled:      true,
				InitialDelay: &metav1.Duration{},
				Endpoint:     "\n",
			},
		},
		Status: unleashv1.ReleaseChannelStatus{
			Phase: unleashv1.ReleaseChannelPhaseRolling,
			ActiveBatch: &unleashv1.ReleaseChannelActiveBatch{
				InstanceNames: []string{"instance-1"},
				TargetImage:   "test:v2",
				StartTime:     metav1.Now(),
			},
		},
	}
	instance := &unleashv1.Unleash{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-1", Namespace: "default"},
		Spec: unleashv1.UnleashSpec{
			ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: releaseChannel.Name},
		},
		Status: unleashv1.UnleashStatus{
			ResolvedReleaseChannelImage: "test:v2",
			Conditions: []metav1.Condition{
				{Type: unleashv1.UnleashStatusConditionTypeReconciled, Status: metav1.ConditionTrue},
				{Type: unleashv1.UnleashStatusConditionTypeConnected, Status: metav1.ConditionTrue},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(releaseChannel, instance).
		WithStatusSubresource(releaseChannel).
		Build()
	reconciler := &ReleaseChannelReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(10),
	}

	_, err := reconciler.executeRollingPhase(context.Background(), releaseChannel, ctrl.Log.WithName("test"))
	require.NoError(t, err)

	updated := &unleashv1.ReleaseChannel{}
	require.NoError(t, fakeClient.Get(context.Background(), releaseChannel.NamespacedName(), updated))
	assert.Equal(t, unleashv1.ReleaseChannelPhaseFailed, updated.Status.Phase)
	assert.Nil(t, updated.Status.ActiveBatch)
}

func TestExecuteRollingPhaseClearsActiveBatchOnTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	startTime := metav1.NewTime(time.Now().Add(-time.Minute))
	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec: unleashv1.ReleaseChannelSpec{
			Image: "test:v2",
			Strategy: unleashv1.ReleaseChannelStrategy{
				MaxUpgradeTime: &metav1.Duration{Duration: time.Second},
			},
		},
		Status: unleashv1.ReleaseChannelStatus{
			Phase:     unleashv1.ReleaseChannelPhaseRolling,
			StartTime: &startTime,
			ActiveBatch: &unleashv1.ReleaseChannelActiveBatch{
				InstanceNames: []string{"instance-1"},
				TargetImage:   "test:v2",
				StartTime:     startTime,
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(releaseChannel).
		WithStatusSubresource(releaseChannel).
		Build()
	reconciler := &ReleaseChannelReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(10),
	}

	_, err := reconciler.executeRollingPhase(context.Background(), releaseChannel, ctrl.Log.WithName("test"))
	require.NoError(t, err)

	updated := &unleashv1.ReleaseChannel{}
	require.NoError(t, fakeClient.Get(context.Background(), releaseChannel.NamespacedName(), updated))
	assert.Equal(t, unleashv1.ReleaseChannelPhaseFailed, updated.Status.Phase)
	assert.Nil(t, updated.Status.ActiveBatch)
}

func TestAreInstancesReadyDoesNotRequireConnectionForRollback(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	releaseChannel := &unleashv1.ReleaseChannel{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rc", Namespace: "default"},
		Spec:       unleashv1.ReleaseChannelSpec{Image: "test:v2"},
		Status: unleashv1.ReleaseChannelStatus{
			Phase:         unleashv1.ReleaseChannelPhaseRollingBack,
			PreviousImage: "test:v1",
		},
	}
	instance := &unleashv1.Unleash{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-1", Namespace: "default"},
		Spec: unleashv1.UnleashSpec{
			ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{Name: releaseChannel.Name},
		},
		Status: unleashv1.UnleashStatus{
			ResolvedReleaseChannelImage: "test:v1",
			Conditions: []metav1.Condition{
				{Type: unleashv1.UnleashStatusConditionTypeReconciled, Status: metav1.ConditionTrue},
				{Type: unleashv1.UnleashStatusConditionTypeConnected, Status: metav1.ConditionFalse},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(releaseChannel, instance).
		Build()
	reconciler := &ReleaseChannelReconciler{Client: fakeClient, Scheme: scheme}

	assert.True(t, reconciler.areInstancesReady(context.Background(), []unleashv1.Unleash{*instance}, "test:v1", false, ctrl.Log.WithName("test")))
	assert.False(t, reconciler.areInstancesReady(context.Background(), []unleashv1.Unleash{*instance}, "test:v1", true, ctrl.Log.WithName("test")))
}

func TestMatchesLabelSelector(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	reconciler := &ReleaseChannelReconciler{
		Scheme:   scheme,
		Recorder: &record.FakeRecorder{},
	}

	tests := []struct {
		name     string
		instance unleashv1.Unleash
		selector metav1.LabelSelector
		expected bool
	}{
		{
			name: "exact match",
			instance: unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"stage": "canary",
						"app":   "unleash",
					},
				},
			},
			selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"stage": "canary",
				},
			},
			expected: true,
		},
		{
			name: "no match",
			instance: unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"stage": "production",
						"app":   "unleash",
					},
				},
			},
			selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"stage": "canary",
				},
			},
			expected: false,
		},
		{
			name: "multiple labels match",
			instance: unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"stage":       "canary",
						"app":         "unleash",
						"environment": "test",
					},
				},
			},
			selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"stage": "canary",
					"app":   "unleash",
				},
			},
			expected: true,
		},
		{
			name: "partial match fails",
			instance: unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"stage": "canary",
					},
				},
			},
			selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"stage": "canary",
					"app":   "unleash",
				},
			},
			expected: false,
		},
		{
			name: "empty labels don't match",
			instance: unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{},
				},
			},
			selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"stage": "canary",
				},
			},
			expected: false,
		},
		{
			name: "nil labels don't match",
			instance: unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Labels: nil,
				},
			},
			selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"stage": "canary",
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reconciler.matchesLabelSelector(tt.instance, tt.selector)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsInstanceReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	reconciler := &ReleaseChannelReconciler{
		Scheme:   scheme,
		Recorder: &record.FakeRecorder{},
	}

	tests := []struct {
		name     string
		instance *unleashv1.Unleash
		expected bool
	}{
		{
			name: "ready instance",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{
						{
							Type:               unleashv1.UnleashStatusConditionTypeReconciled,
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 2,
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "stale ready condition",
			instance: &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{
						{
							Type:               unleashv1.UnleashStatusConditionTypeReconciled,
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 1,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "not ready instance",
			instance: &unleashv1.Unleash{
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{
						{
							Type:   unleashv1.UnleashStatusConditionTypeReconciled,
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "unknown condition status",
			instance: &unleashv1.Unleash{
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{
						{
							Type:   unleashv1.UnleashStatusConditionTypeReconciled,
							Status: metav1.ConditionUnknown,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "no reconciled condition",
			instance: &unleashv1.Unleash{
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{
						{
							Type:   unleashv1.UnleashStatusConditionTypeConnected,
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "no conditions",
			instance: &unleashv1.Unleash{
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reconciler.isInstanceReady(tt.instance)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestInstanceConnected(t *testing.T) {
	tests := []struct {
		name               string
		generation         int64
		observedGeneration int64
		status             metav1.ConditionStatus
		expected           bool
	}{
		{
			name:               "connected for current generation",
			generation:         2,
			observedGeneration: 2,
			status:             metav1.ConditionTrue,
			expected:           true,
		},
		{
			name:               "stale connected condition",
			generation:         2,
			observedGeneration: 1,
			status:             metav1.ConditionTrue,
			expected:           false,
		},
		{
			name:               "current generation not connected",
			generation:         2,
			observedGeneration: 2,
			status:             metav1.ConditionFalse,
			expected:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{Generation: tt.generation},
				Status: unleashv1.UnleashStatus{
					Conditions: []metav1.Condition{
						{
							Type:               unleashv1.UnleashStatusConditionTypeConnected,
							Status:             tt.status,
							ObservedGeneration: tt.observedGeneration,
						},
					},
				},
			}

			assert.Equal(t, tt.expected, instanceConnected(instance))
		})
	}
}

func TestUpdateInstanceCounts(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	reconciler := &ReleaseChannelReconciler{
		Scheme:   scheme,
		Recorder: &record.FakeRecorder{},
	}

	tests := []struct {
		name                            string
		releaseChannel                  *unleashv1.ReleaseChannel
		targetInstances                 []unleashv1.Unleash
		expectedInstances               int
		expectedInstancesUpToDate       int
		expectedCanaryInstances         int
		expectedCanaryInstancesUpToDate int
		expectedProgress                int
	}{
		{
			name: "all instances up to date without canary",
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: false,
						},
					},
				},
			},
			targetInstances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "instance1"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "instance2"},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2",
					},
				},
			},
			expectedInstances:               2,
			expectedInstancesUpToDate:       2,
			expectedCanaryInstances:         0,
			expectedCanaryInstancesUpToDate: 0,
			expectedProgress:                100,
		},
		{
			name: "mixed state with canary deployment",
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
					Strategy: unleashv1.ReleaseChannelStrategy{
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: true,
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"stage": "canary",
								},
							},
						},
					},
				},
			},
			targetInstances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "canary-instance",
						Labels: map[string]string{
							"stage": "canary",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2", // Up to date
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "production-instance1",
						Labels: map[string]string{
							"stage": "production",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v1", // Not up to date
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "production-instance2",
						Labels: map[string]string{
							"stage": "production",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "test:v2", // Up to date
					},
				},
			},
			expectedInstances:               3,
			expectedInstancesUpToDate:       2, // canary + production-instance2
			expectedCanaryInstances:         1,
			expectedCanaryInstancesUpToDate: 1,
			expectedProgress:                66, // 2/3 * 100 = 66
		},
		{
			name: "no instances",
			releaseChannel: &unleashv1.ReleaseChannel{
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "test:v2",
				},
			},
			targetInstances:                 []unleashv1.Unleash{},
			expectedInstances:               0,
			expectedInstancesUpToDate:       0,
			expectedCanaryInstances:         0,
			expectedCanaryInstancesUpToDate: 0,
			expectedProgress:                100, // 100% when no instances
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset status
			tt.releaseChannel.Status = unleashv1.ReleaseChannelStatus{}

			reconciler.updateInstanceCounts(tt.releaseChannel, tt.targetInstances)

			assert.Equal(t, tt.expectedInstances, tt.releaseChannel.Status.Instances)
			assert.Equal(t, tt.expectedInstancesUpToDate, tt.releaseChannel.Status.InstancesUpToDate)
			assert.Equal(t, tt.expectedCanaryInstances, tt.releaseChannel.Status.CanaryInstances)
			assert.Equal(t, tt.expectedCanaryInstancesUpToDate, tt.releaseChannel.Status.CanaryInstancesUpToDate)
			assert.Equal(t, tt.expectedProgress, tt.releaseChannel.Status.Progress)
		})
	}
}

func TestReleaseChannelStatusEqual(t *testing.T) {
	now := metav1.Now()
	earlier := metav1.NewTime(now.Add(-time.Hour))

	tests := []struct {
		name     string
		a        *unleashv1.ReleaseChannelStatus
		b        *unleashv1.ReleaseChannelStatus
		expected bool
	}{
		{
			name:     "both empty",
			a:        &unleashv1.ReleaseChannelStatus{},
			b:        &unleashv1.ReleaseChannelStatus{},
			expected: true,
		},
		{
			// This function decides whether status is written at all, so a field
			// missing from it is silently dropped and then overwritten from the
			// API server. Every field that carries state across reconciles has to
			// be here; these three were each added with a fix that depends on
			// them surviving the round trip.
			name:     "differing FailedImage",
			a:        &unleashv1.ReleaseChannelStatus{FailedImage: "unleash:v1"},
			b:        &unleashv1.ReleaseChannelStatus{},
			expected: false,
		},
		{
			name:     "differing ResumeProgress",
			a:        &unleashv1.ReleaseChannelStatus{ResumeProgress: 7},
			b:        &unleashv1.ReleaseChannelStatus{},
			expected: false,
		},
		{
			name:     "LastDeployTime set on one side only",
			a:        &unleashv1.ReleaseChannelStatus{LastDeployTime: &now},
			b:        &unleashv1.ReleaseChannelStatus{},
			expected: false,
		},
		{
			name:     "differing LastDeployTime",
			a:        &unleashv1.ReleaseChannelStatus{LastDeployTime: &now},
			b:        &unleashv1.ReleaseChannelStatus{LastDeployTime: &earlier},
			expected: false,
		},
		{
			name: "identical statuses",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:             unleashv1.ReleaseChannelPhaseIdle,
				Instances:         5,
				InstancesUpToDate: 5,
				Progress:          100,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:             unleashv1.ReleaseChannelPhaseIdle,
				Instances:         5,
				InstancesUpToDate: 5,
				Progress:          100,
			},
			expected: true,
		},
		{
			name: "different phase",
			a: &unleashv1.ReleaseChannelStatus{
				Phase: unleashv1.ReleaseChannelPhaseIdle,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase: unleashv1.ReleaseChannelPhaseRolling,
			},
			expected: false,
		},
		{
			name: "different instances count",
			a: &unleashv1.ReleaseChannelStatus{
				Instances: 5,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Instances: 6,
			},
			expected: false,
		},
		{
			name: "different progress",
			a: &unleashv1.ReleaseChannelStatus{
				Progress: 50,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Progress: 75,
			},
			expected: false,
		},
		{
			name: "different InstanceImages",
			a: &unleashv1.ReleaseChannelStatus{
				InstanceImages: map[string]string{"a": "v1"},
			},
			b: &unleashv1.ReleaseChannelStatus{
				InstanceImages: map[string]string{"a": "v2"},
			},
			expected: false,
		},
		{
			name: "nil and active batch differ",
			a:    &unleashv1.ReleaseChannelStatus{},
			b: &unleashv1.ReleaseChannelStatus{
				ActiveBatch: &unleashv1.ReleaseChannelActiveBatch{
					InstanceNames: []string{"instance-1"},
					TargetImage:   "test:v2",
					StartTime:     now,
				},
			},
			expected: false,
		},
		{
			name: "active batches with different targets differ",
			a: &unleashv1.ReleaseChannelStatus{
				ActiveBatch: &unleashv1.ReleaseChannelActiveBatch{
					InstanceNames: []string{"instance-1"},
					TargetImage:   "test:v2",
					StartTime:     now,
				},
			},
			b: &unleashv1.ReleaseChannelStatus{
				ActiveBatch: &unleashv1.ReleaseChannelActiveBatch{
					InstanceNames: []string{"instance-1"},
					TargetImage:   "test:v3",
					StartTime:     now,
				},
			},
			expected: false,
		},
		{
			name: "same InstanceImages",
			a: &unleashv1.ReleaseChannelStatus{
				InstanceImages: map[string]string{"a": "v1", "b": "v2"},
			},
			b: &unleashv1.ReleaseChannelStatus{
				InstanceImages: map[string]string{"a": "v1", "b": "v2"},
			},
			expected: true,
		},
		{
			name: "nil vs empty InstanceImages",
			a: &unleashv1.ReleaseChannelStatus{
				InstanceImages: nil,
			},
			b: &unleashv1.ReleaseChannelStatus{
				InstanceImages: map[string]string{},
			},
			expected: false, // reflect.DeepEqual treats nil and empty map as different
		},
		{
			name: "different conditions",
			a: &unleashv1.ReleaseChannelStatus{
				Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "OK"},
				},
			},
			b: &unleashv1.ReleaseChannelStatus{
				Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NotReady"},
				},
			},
			expected: false,
		},
		{
			name: "same conditions different LastTransitionTime",
			a: &unleashv1.ReleaseChannelStatus{
				Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "OK", LastTransitionTime: now},
				},
			},
			b: &unleashv1.ReleaseChannelStatus{
				Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "OK", LastTransitionTime: metav1.Time{}},
				},
			},
			expected: true, // LastTransitionTime is ignored
		},
		{
			name: "same status different LastReconcileTime - should be equal",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:             unleashv1.ReleaseChannelPhaseIdle,
				LastReconcileTime: &now,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:             unleashv1.ReleaseChannelPhaseIdle,
				LastReconcileTime: nil,
			},
			expected: true, // Time fields are ignored
		},
		{
			name: "different FailureReason",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:         unleashv1.ReleaseChannelPhaseFailed,
				FailureReason: "error 1",
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:         unleashv1.ReleaseChannelPhaseFailed,
				FailureReason: "error 2",
			},
			expected: false,
		},
		{
			name: "different InstanceStatus",
			a: &unleashv1.ReleaseChannelStatus{
				InstanceStatus: []unleashv1.InstanceStatus{
					{Name: "inst1", Ready: true},
				},
			},
			b: &unleashv1.ReleaseChannelStatus{
				InstanceStatus: []unleashv1.InstanceStatus{
					{Name: "inst1", Ready: false},
				},
			},
			expected: false,
		},
		{
			name: "different RetryCount",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:      unleashv1.ReleaseChannelPhaseFailed,
				RetryCount: 1,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:      unleashv1.ReleaseChannelPhaseFailed,
				RetryCount: 2,
			},
			expected: false,
		},
		{
			name: "nil vs non-nil LastFailureTime",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:           unleashv1.ReleaseChannelPhaseFailed,
				LastFailureTime: nil,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:           unleashv1.ReleaseChannelPhaseFailed,
				LastFailureTime: &now,
			},
			expected: false,
		},
		{
			name: "different LastFailureTime values",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:           unleashv1.ReleaseChannelPhaseFailed,
				LastFailureTime: &now,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:           unleashv1.ReleaseChannelPhaseFailed,
				LastFailureTime: &metav1.Time{Time: now.Add(-5 * time.Minute)},
			},
			expected: false,
		},
		{
			name: "same RetryCount and LastFailureTime",
			a: &unleashv1.ReleaseChannelStatus{
				Phase:           unleashv1.ReleaseChannelPhaseFailed,
				RetryCount:      3,
				LastFailureTime: &now,
			},
			b: &unleashv1.ReleaseChannelStatus{
				Phase:           unleashv1.ReleaseChannelPhaseFailed,
				RetryCount:      3,
				LastFailureTime: &now,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := releaseChannelStatusEqual(tt.a, tt.b)
			assert.Equal(t, tt.expected, result, "releaseChannelStatusEqual(%+v, %+v)", tt.a, tt.b)
		})
	}
}

func TestUpdateInstanceCounts_VersionFromCorrectReleaseChannel(t *testing.T) {
	// This test verifies the fix for a bug where switching an Unleash instance
	// from one ReleaseChannel to another caused the new ReleaseChannel's status.version
	// to be updated to an older version. The issue occurred because the version was
	// captured from any up-to-date instance without verifying that the instance's
	// status.releaseChannelName matched the current ReleaseChannel.

	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	reconciler := &ReleaseChannelReconciler{
		Scheme:   scheme,
		Recorder: &record.FakeRecorder{},
	}

	tests := []struct {
		name            string
		releaseChannel  *unleashv1.ReleaseChannel
		targetInstances []unleashv1.Unleash
		expectedVersion string
		description     string
	}{
		{
			name: "instance switching from old channel - version not captured",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "new-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "unleash:v5.0",
				},
			},
			targetInstances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "switching-instance",
						Namespace: "default",
					},
					Spec: unleashv1.UnleashSpec{
						ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
							Name: "new-channel", // spec points to new channel
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "unleash:v5.0", // happens to match new channel's image
						ReleaseChannelName:          "old-channel",  // but status still shows old channel
						Version:                     "4.20.0",       // old version from old channel
					},
				},
			},
			expectedVersion: "", // should NOT capture version from switching instance
			description:     "Version should not be captured from instance still tracking old release channel",
		},
		{
			name: "instance properly managed by this channel - version captured",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "unleash:v5.0",
				},
			},
			targetInstances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "managed-instance",
						Namespace: "default",
					},
					Spec: unleashv1.UnleashSpec{
						ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
							Name: "my-channel",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "unleash:v5.0",
						ReleaseChannelName:          "my-channel", // correctly tracking this channel
						Version:                     "5.0.0",
					},
				},
			},
			expectedVersion: "5.0.0", // should capture version from properly managed instance
			description:     "Version should be captured from instance managed by this release channel",
		},
		{
			name: "mix of switching and properly managed instances",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "new-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "unleash:v5.0",
				},
			},
			targetInstances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "switching-instance",
						Namespace: "default",
					},
					Spec: unleashv1.UnleashSpec{
						ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
							Name: "new-channel",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "unleash:v5.0",
						ReleaseChannelName:          "old-channel", // still tracking old channel
						Version:                     "4.20.0",      // old version
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "properly-managed",
						Namespace: "default",
					},
					Spec: unleashv1.UnleashSpec{
						ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
							Name: "new-channel",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "unleash:v5.0",
						ReleaseChannelName:          "new-channel", // correctly tracking new channel
						Version:                     "5.0.0",       // correct version
					},
				},
			},
			expectedVersion: "5.0.0", // should capture version from properly managed instance, not switching one
			description:     "Version should be captured from properly managed instance, ignoring switching instance",
		},
		{
			name: "all instances not yet updated to this channel",
			releaseChannel: &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "new-channel",
					Namespace: "default",
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "unleash:v5.0",
				},
				Status: unleashv1.ReleaseChannelStatus{
					Version: "5.0.0", // existing version should be preserved
				},
			},
			targetInstances: []unleashv1.Unleash{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "switching-instance",
						Namespace: "default",
					},
					Spec: unleashv1.UnleashSpec{
						ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
							Name: "new-channel",
						},
					},
					Status: unleashv1.UnleashStatus{
						ResolvedReleaseChannelImage: "unleash:v5.0",
						ReleaseChannelName:          "old-channel",
						Version:                     "4.20.0",
					},
				},
			},
			expectedVersion: "5.0.0", // should preserve existing version when no valid version found
			description:     "Existing version should be preserved when no properly managed instances are found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Preserve existing version for the test case
			existingVersion := tt.releaseChannel.Status.Version

			reconciler.updateInstanceCounts(tt.releaseChannel, tt.targetInstances)

			if tt.expectedVersion == "" {
				// If we expect no version to be captured, the existing version should be preserved
				assert.Equal(t, existingVersion, tt.releaseChannel.Status.Version, tt.description)
			} else {
				assert.Equal(t, tt.expectedVersion, tt.releaseChannel.Status.Version, tt.description)
			}
		})
	}
}

func TestReconcile_ConflictRequeuesWithoutFailing(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	conflictErr := apierrors.NewConflict(
		schema.GroupResource{Group: "unleash.nais.io", Resource: "releasechannels"},
		"test-rc",
		fmt.Errorf("the object has been modified"),
	)

	tests := []struct {
		name  string
		phase unleashv1.ReleaseChannelPhase
	}{
		{name: "canary phase conflict requeues", phase: unleashv1.ReleaseChannelPhaseCanary},
		{name: "rolling phase conflict requeues", phase: unleashv1.ReleaseChannelPhaseRolling},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-rc",
					Namespace:  "default",
					Finalizers: []string{ReleaseChannelFinalizer},
				},
				Spec: unleashv1.ReleaseChannelSpec{
					Image: "unleash:v5.0",
					Strategy: unleashv1.ReleaseChannelStrategy{
						MaxParallel: 1,
						Canary: unleashv1.ReleaseChannelCanary{
							Enabled: tt.phase == unleashv1.ReleaseChannelPhaseCanary,
						},
					},
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase: tt.phase,
					Conditions: []metav1.Condition{
						{
							Type:               unleashv1.ReleaseChannelStatusConditionTypeReconciled,
							Status:             metav1.ConditionTrue,
							Reason:             "InProgress",
							Message:            "Rollout in progress",
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			}

			instance := &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "unleash-1",
					Namespace: "default",
				},
				Spec: unleashv1.UnleashSpec{
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "test-rc",
					},
				},
				Status: unleashv1.UnleashStatus{
					ResolvedReleaseChannelImage: "unleash:v4.0",
					ReleaseChannelName:          "test-rc",
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rc, instance).
				WithStatusSubresource(rc, instance).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						return conflictErr
					},
				}).
				Build()

			reconciler := &ReleaseChannelReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
				Tracer:   otel.Tracer("test"),
			}

			result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "test-rc", Namespace: "default"},
			})

			assert.NoError(t, err, "conflict should not be returned as error")
			assert.True(t, result.Requeue, "conflict should trigger requeue")

			// Verify the phase was NOT changed to Failed
			freshRC := &unleashv1.ReleaseChannel{}
			require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-rc", Namespace: "default"}, freshRC))
			assert.NotEqual(t, unleashv1.ReleaseChannelPhaseFailed, freshRC.Status.Phase, "phase should not be Failed after conflict")
			assert.NotEqual(t, unleashv1.ReleaseChannelPhaseRollingBack, freshRC.Status.Phase, "phase should not be RollingBack after conflict")
		})
	}
}

func TestIsTransientError(t *testing.T) {
	tests := []struct {
		name     string
		reason   string
		expected bool
	}{
		// Transient errors - should return true
		{name: "conflict error", reason: "Operation cannot be fulfilled on releasechannels.unleash.nais.io \"test\": the object has been modified", expected: true},
		{name: "conflict keyword", reason: "resource conflict during update", expected: true},
		{name: "timeout error", reason: "context deadline exceeded", expected: true},
		{name: "connection refused", reason: "dial tcp 10.0.0.1:443: connection refused", expected: true},
		{name: "connection reset", reason: "read tcp: connection reset by peer", expected: true},
		{name: "i/o timeout", reason: "dial tcp: i/o timeout", expected: true},
		{name: "no such host", reason: "dial tcp: lookup example.com: no such host", expected: true},
		{name: "generic timeout", reason: "request timeout after 30s", expected: true},
		{name: "temporary failure", reason: "temporary failure in name resolution", expected: true},
		{name: "case insensitive", reason: "CONFLICT during status update", expected: true},

		// Permanent errors - should return false
		{name: "health check failed", reason: "health check failed: HTTP 500", expected: false},
		{name: "image pull error", reason: "failed to pull image: ImagePullBackOff", expected: false},
		{name: "invalid configuration", reason: "invalid release channel configuration", expected: false},
		{name: "permission denied", reason: "forbidden: User cannot update resource", expected: false},
		{name: "not found", reason: "Unleash instance not found", expected: false},
		{name: "empty reason", reason: "", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isTransientError(tt.reason)
			assert.Equal(t, tt.expected, result, "isTransientError(%q) should be %v", tt.reason, tt.expected)
		})
	}
}

func TestCalculateTransientBackoff(t *testing.T) {
	tests := []struct {
		retryCount int
		expected   time.Duration
	}{
		{retryCount: 0, expected: 30 * time.Second},
		{retryCount: 1, expected: 60 * time.Second},
		{retryCount: 2, expected: 2 * time.Minute},
		{retryCount: 3, expected: 4 * time.Minute},
		{retryCount: 4, expected: 8 * time.Minute},
		{retryCount: 5, expected: 8 * time.Minute},  // capped
		{retryCount: 10, expected: 8 * time.Minute}, // capped
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("retry_%d", tt.retryCount), func(t *testing.T) {
			result := calculateTransientBackoff(tt.retryCount)
			assert.Equal(t, tt.expected, result, "calculateTransientBackoff(%d) should be %v", tt.retryCount, tt.expected)
		})
	}
}

func TestExecuteFailedPhaseTransientRetry(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, unleashv1.AddToScheme(scheme))

	tests := []struct {
		name                 string
		failureReason        string
		retryCount           int
		lastFailureTime      *metav1.Time
		expectPhase          string
		expectRetryCount     int
		expectLastFailureNil bool
	}{
		{
			name:                 "transient error with nil LastFailureTime sets timestamp",
			failureReason:        "the object has been modified",
			retryCount:           0,
			lastFailureTime:      nil,
			expectPhase:          string(unleashv1.ReleaseChannelPhaseFailed),
			expectRetryCount:     0,
			expectLastFailureNil: false,
		},
		{
			name:                 "transient error with old LastFailureTime triggers retry",
			failureReason:        "context deadline exceeded",
			retryCount:           0,
			lastFailureTime:      &metav1.Time{Time: time.Now().Add(-1 * time.Minute)},
			expectPhase:          string(unleashv1.ReleaseChannelPhaseIdle),
			expectRetryCount:     1,
			expectLastFailureNil: true,
		},
		{
			name:                 "transient error at max retries does not retry",
			failureReason:        "connection refused",
			retryCount:           5,
			lastFailureTime:      &metav1.Time{Time: time.Now().Add(-10 * time.Minute)},
			expectPhase:          string(unleashv1.ReleaseChannelPhaseFailed),
			expectRetryCount:     5,
			expectLastFailureNil: false,
		},
		{
			name:                 "non-transient error does not trigger retry",
			failureReason:        "health check failed: HTTP 500",
			retryCount:           0,
			lastFailureTime:      &metav1.Time{Time: time.Now().Add(-1 * time.Minute)},
			expectPhase:          string(unleashv1.ReleaseChannelPhaseFailed),
			expectRetryCount:     0,
			expectLastFailureNil: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &unleashv1.ReleaseChannel{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rc",
					Namespace: "default",
				},
				Status: unleashv1.ReleaseChannelStatus{
					Phase:           unleashv1.ReleaseChannelPhaseFailed,
					FailureReason:   tt.failureReason,
					RetryCount:      tt.retryCount,
					LastFailureTime: tt.lastFailureTime,
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rc).
				WithStatusSubresource(rc).
				Build()

			reconciler := &ReleaseChannelReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
				Tracer:   otel.Tracer("test"),
			}

			log := ctrl.Log.WithName("test")
			_, err := reconciler.executeFailedPhase(context.Background(), rc, log)
			assert.NoError(t, err)

			// Fetch updated resource
			updated := &unleashv1.ReleaseChannel{}
			require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-rc", Namespace: "default"}, updated))

			assert.Equal(t, tt.expectPhase, string(updated.Status.Phase), "phase mismatch")
			assert.Equal(t, tt.expectRetryCount, updated.Status.RetryCount, "retry count mismatch")
			if tt.expectLastFailureNil {
				assert.Nil(t, updated.Status.LastFailureTime, "LastFailureTime should be nil")
			} else {
				assert.NotNil(t, updated.Status.LastFailureTime, "LastFailureTime should not be nil")
			}
		})
	}
}

// nonZeroValue builds a value distinguishable from the zero value, for the kinds
// ReleaseChannelStatus actually uses. It aims only to differ — nothing here is
// meaningful data, because the test only needs two statuses that are not equal.
func nonZeroValue(t reflect.Type) (reflect.Value, bool) {
	switch t.Kind() {
	case reflect.String:
		return reflect.ValueOf("mutated").Convert(t), true
	case reflect.Bool:
		return reflect.ValueOf(true), true
	case reflect.Int, reflect.Int32, reflect.Int64:
		return reflect.ValueOf(int64(7)).Convert(t), true
	case reflect.Pointer:
		// Non-nil against nil. Every pointer comparison in the function checks
		// that before looking at the value, so the zero element is enough.
		return reflect.New(t.Elem()), true
	case reflect.Slice:
		// One zero element against none. Both slice comparisons check length.
		return reflect.MakeSlice(t, 1, 1), true
	case reflect.Map:
		key, ok := nonZeroValue(t.Key())
		if !ok {
			return reflect.Value{}, false
		}
		value, ok := nonZeroValue(t.Elem())
		if !ok {
			return reflect.Value{}, false
		}
		m := reflect.MakeMap(t)
		m.SetMapIndex(key, value)
		return m, true
	}
	return reflect.Value{}, false
}

// TestReleaseChannelStatusEqualComparesEveryField walks ReleaseChannelStatus and
// asserts that changing any one field on its own is enough to make
// releaseChannelStatusEqual report a difference.
//
// The table above documents intent and gives readable failures, but it only
// catches a comparison being removed. The hazard that actually produced two bugs
// in this controller is a field being added to the struct and forgotten in the
// function: the table stays green because nobody writes a case for a field
// nobody remembered. Reflection has no list to forget.
//
// It matters because releaseChannelStatusEqual decides whether status is written
// at all. A field it does not compare is dropped from every write and then
// overwritten in memory from the API server, so the value never survives a
// reconcile.
func TestReleaseChannelStatusEqualComparesEveryField(t *testing.T) {
	// Fields deliberately left out of the comparison. Everything in here is a
	// decision a reviewer should be able to challenge; everything not in here
	// must be compared.
	excluded := map[string]string{
		"LastReconcileTime": "by design a per-reconcile timestamp. Comparing it would make every " +
			"reconcile write status, and a status write schedules the next reconcile. It is in " +
			"fact never written today (#812), so the exclusion rests on what the field is for " +
			"rather than on what it currently does.",
	}

	statusType := reflect.TypeOf(unleashv1.ReleaseChannelStatus{})
	for i := 0; i < statusType.NumField(); i++ {
		field := statusType.Field(i)

		t.Run(field.Name, func(t *testing.T) {
			if reason, excludedField := excluded[field.Name]; excludedField {
				t.Logf("%s is deliberately not compared: %s", field.Name, reason)
				return
			}

			value, ok := nonZeroValue(field.Type)
			if !ok {
				// Failing rather than skipping: a kind this helper cannot build
				// is a field nothing is checking, and a skip is exactly the
				// silence this test exists to remove.
				t.Fatalf("no non-zero value for %s of kind %s — teach nonZeroValue about it, "+
					"or add the field to the excluded map with a reason", field.Name, field.Type.Kind())
			}

			mutated := &unleashv1.ReleaseChannelStatus{}
			reflect.ValueOf(mutated).Elem().Field(i).Set(value)

			assert.False(t, releaseChannelStatusEqual(&unleashv1.ReleaseChannelStatus{}, mutated),
				"%s is not compared by releaseChannelStatusEqual, so a status update that only "+
					"changes it is silently dropped", field.Name)
		})
	}
}
