package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.opentelemetry.io/otel/trace/noop"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	unleashv1 "github.com/nais/unleasherator/api/v1"
)

// getMetricValue extracts the gauge value for a specific label set from unleashStatus
// by collecting from the registry. This avoids creating series when checking existence.
func getMetricValue(namespace, name, status, version, releaseChannel string) (float64, bool) {
	ch := make(chan prometheus.Metric, 1024)
	unleashStatus.Collect(ch)
	close(ch)

	targetLabels := map[string]string{
		"namespace":       namespace,
		"name":            name,
		"status":          status,
		"version":         version,
		"release_channel": releaseChannel,
	}

	for metric := range ch {
		var m dto.Metric
		if err := metric.Write(&m); err != nil {
			continue
		}

		if len(m.Label) != len(targetLabels) {
			continue
		}

		// Match by label name, not position (labels may be sorted differently)
		match := true
		for _, label := range m.Label {
			expected, ok := targetLabels[label.GetName()]
			if !ok || label.GetValue() != expected {
				match = false
				break
			}
		}

		if !match {
			continue
		}

		if m.Gauge == nil {
			return 0, false
		}

		return m.Gauge.GetValue(), true
	}

	return 0, false
}

var _ = Describe("MetricsInitializer", func() {
	var testCounter int

	Context("When initializing metrics for existing resources", func() {
		It("Should initialize Unleash metrics without panicking (correct label count)", func() {
			ctx := context.Background()
			testCounter++
			namespace := fmt.Sprintf("metrics-init-test-%d-%d", time.Now().UnixNano(), testCounter)
			// Use unique name to avoid metric collisions with other tests
			unleashName := fmt.Sprintf("mi-unleash-%d-%d", time.Now().UnixNano(), testCounter)

			By("Creating a test namespace")
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(ctx, ns)).Should(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })

			By("Creating an Unleash resource with version and release channel")
			unleash := &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      unleashName,
					Namespace: namespace,
				},
				Spec: unleashv1.UnleashSpec{
					Database: unleashv1.UnleashDatabaseConfig{
						URL: "postgres://test:test@localhost:5432/test",
					},
					ReleaseChannel: unleashv1.UnleashReleaseChannelConfig{
						Name: "stable",
					},
				},
			}
			Expect(k8sClient.Create(ctx, unleash)).Should(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, unleash) })

			By("Setting the Unleash status with version and conditions")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, unleash.NamespacedName(), unleash); err != nil {
					return err
				}
				unleash.Status.Version = "6.3.0"
				unleash.Status.Reconciled = true
				unleash.Status.Connected = true
				unleash.Status.Conditions = []metav1.Condition{
					{
						Type:               unleashv1.UnleashStatusConditionTypeReconciled,
						Status:             metav1.ConditionTrue,
						Reason:             "Reconciling",
						Message:            "Test",
						LastTransitionTime: metav1.Now(),
					},
					{
						Type:               unleashv1.UnleashStatusConditionTypeConnected,
						Status:             metav1.ConditionTrue,
						Reason:             "Reconciling",
						Message:            "Test",
						LastTransitionTime: metav1.Now(),
					},
				}
				return k8sClient.Status().Update(ctx, unleash)
			}, time.Second*5, time.Millisecond*100).Should(Succeed())

			By("Running the MetricsInitializer - this should not panic")
			// The main purpose of this test is to catch label cardinality mismatch panics
			// If initUnleashMetrics uses wrong number of labels, Prometheus will panic
			initializer := &MetricsInitializer{Client: k8sClient}
			Expect(initializer.initUnleashMetrics(ctx)).To(Succeed())
		})

		It("Should use default values when version and release channel are empty", func() {
			ctx := context.Background()
			testCounter++
			namespace := fmt.Sprintf("metrics-init-test-%d-%d", time.Now().UnixNano(), testCounter)
			// Use unique name to avoid metric collisions with other tests
			unleashName := fmt.Sprintf("mi-defaults-%d-%d", time.Now().UnixNano(), testCounter)

			By("Creating a test namespace")
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(k8sClient.Create(ctx, ns)).Should(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })

			By("Creating an Unleash resource without version or release channel")
			unleash := &unleashv1.Unleash{
				ObjectMeta: metav1.ObjectMeta{
					Name:      unleashName,
					Namespace: namespace,
				},
				Spec: unleashv1.UnleashSpec{
					Database: unleashv1.UnleashDatabaseConfig{
						URL: "postgres://test:test@localhost:5432/test",
					},
				},
			}
			Expect(k8sClient.Create(ctx, unleash)).Should(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, unleash) })

			By("Setting minimal status conditions")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, unleash.NamespacedName(), unleash); err != nil {
					return err
				}
				unleash.Status.Conditions = []metav1.Condition{
					{
						Type:               unleashv1.UnleashStatusConditionTypeReconciled,
						Status:             metav1.ConditionFalse,
						Reason:             "Reconciling",
						Message:            "Test",
						LastTransitionTime: metav1.Now(),
					},
				}
				return k8sClient.Status().Update(ctx, unleash)
			}, time.Second*5, time.Millisecond*100).Should(Succeed())

			By("Running the MetricsInitializer - this should not panic")
			// This tests that empty version/releaseChannel are handled with defaults
			initializer := &MetricsInitializer{Client: k8sClient}
			Expect(initializer.initUnleashMetrics(ctx)).To(Succeed())
		})
	})

	Context("When two namespaces have an Unleash with the same name", func() {
		It("Should only replace or delete the series of the namespace that changed", func() {
			testCounter++
			name := fmt.Sprintf("same-name-%d-%d", time.Now().UnixNano(), testCounter)
			connected := unleashv1.UnleashStatusConditionTypeConnected
			newUnleash := func(namespace, version string) *unleashv1.Unleash {
				return &unleashv1.Unleash{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
					Status:     unleashv1.UnleashStatus{Version: version},
				}
			}
			DeferCleanup(func() {
				unleashStatus.DeletePartialMatch(prometheus.Labels{"name": name})
			})

			setUnleashStatusMetric(newUnleash("ns-a", "5.0.0"), connected, 0)
			setUnleashStatusMetric(newUnleash("ns-b", "5.0.0"), connected, 1)

			By("Changing the version in ns-a")
			setUnleashStatusMetric(newUnleash("ns-a", "6.0.0"), connected, 1)

			_, found := getMetricValue("ns-a", name, connected, "5.0.0", "none")
			Expect(found).To(BeFalse(), "stale version series in ns-a should be gone")
			val, found := getMetricValue("ns-a", name, connected, "6.0.0", "none")
			Expect(found).To(BeTrue())
			Expect(val).To(Equal(1.0))
			_, found = getMetricValue("ns-b", name, connected, "5.0.0", "none")
			Expect(found).To(BeTrue(), "ns-b should be untouched by the change in ns-a")

			By("Reconciling a deleted Unleash in ns-a")
			reconciler := &UnleashReconciler{Client: k8sClient, Tracer: noop.NewTracerProvider().Tracer("test")}
			_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns-a", Name: name}})
			Expect(err).NotTo(HaveOccurred())

			_, found = getMetricValue("ns-a", name, connected, "6.0.0", "none")
			Expect(found).To(BeFalse(), "deleted instance in ns-a should have no series")
			_, found = getMetricValue("ns-b", name, connected, "5.0.0", "none")
			Expect(found).To(BeTrue(), "ns-b should be untouched by the deletion in ns-a")
		})
	})

	Context("When updating status with version changes", func() {
		It("Should delete stale metrics when version changes to prevent alert matching", func() {
			testCounter++
			// Use unique name to avoid metric collisions with other tests - regression test for stale metric alerts
			unleashName := fmt.Sprintf("stale-metric-test-%d-%d", time.Now().UnixNano(), testCounter)
			oldVersion := "5.0.0"
			newVersion := "6.0.0"
			releaseChannel := "none"
			statusType := unleashv1.UnleashStatusConditionTypeConnected

			By("Setting up an initial metric with the old version")
			unleashStatus.WithLabelValues("stale-ns", unleashName, statusType, oldVersion, releaseChannel).Set(0)
			DeferCleanup(func() {
				// Clean up metrics after test
				unleashStatus.DeletePartialMatch(prometheus.Labels{"name": unleashName})
			})

			By("Verifying the old version metric exists")
			val, found := getMetricValue("stale-ns", unleashName, statusType, oldVersion, releaseChannel)
			Expect(found).To(BeTrue(), "old version metric should exist")
			Expect(val).To(Equal(0.0), "old version metric should be 0 (disconnected)")

			By("Simulating updateStatus behavior: delete partial match then set new metric")
			// This mirrors what updateStatus does - delete old metrics before setting new ones
			unleashStatus.DeletePartialMatch(prometheus.Labels{"namespace": "stale-ns", "name": unleashName, "status": statusType})
			unleashStatus.WithLabelValues("stale-ns", unleashName, statusType, newVersion, releaseChannel).Set(1)

			By("Verifying the new version metric exists with correct value")
			val, found = getMetricValue("stale-ns", unleashName, statusType, newVersion, releaseChannel)
			Expect(found).To(BeTrue(), "new version metric should exist")
			Expect(val).To(Equal(1.0), "new version metric should be 1 (connected)")

			By("Verifying the old version metric was deleted")
			// DeleteLabelValues returns false if the series doesn't exist
			deleted := unleashStatus.DeleteLabelValues("stale-ns", unleashName, statusType, oldVersion, releaseChannel)
			Expect(deleted).To(BeFalse(), "old version metric series should no longer exist after DeletePartialMatch")

			By("Ensuring the new version metric still exists with correct value")
			newVal, found := getMetricValue("stale-ns", unleashName, statusType, newVersion, releaseChannel)
			Expect(found).To(BeTrue(), "new version metric should still exist")
			Expect(newVal).To(Equal(1.0), "new version metric should be 1 (connected)")
		})
	})
})
