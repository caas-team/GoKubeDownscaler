package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	client "github.com/caas-team/gokubedownscaler/internal/api/kubernetes"
	"github.com/caas-team/gokubedownscaler/internal/pkg/metrics"
	"github.com/caas-team/gokubedownscaler/internal/pkg/scalable"
	"github.com/caas-team/gokubedownscaler/internal/pkg/values"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type MockClient struct {
	client.Client
	mock.Mock
}

func (m *MockClient) GetNamespaceAnnotations(namespace string, ctx context.Context) (map[string]string, error) {
	args := m.Called(namespace, ctx)
	return args.Get(0).(map[string]string), args.Error(1)
}

func (m *MockClient) DownscaleWorkload(
	replicas values.Replicas,
	workload scalable.Workload,
	ctx context.Context,
	logger *slog.Logger,
) (*metrics.SavedResources, error) {
	args := m.Called(replicas, workload, ctx, logger)
	return args.Get(0).(*metrics.SavedResources), args.Error(1)
}

func (m *MockClient) UpscaleWorkload(workload scalable.Workload, ctx context.Context, logger *slog.Logger) error {
	args := m.Called(workload, ctx, logger)
	return args.Error(0)
}

type MockWorkload struct {
	scalable.Workload
	mock.Mock
}

func (m *MockWorkload) GetNamespace() string {
	args := m.Called()
	return args.String(0)
}

func (m *MockWorkload) GetName() string {
	args := m.Called()
	return args.String(0)
}

func (m *MockWorkload) GetAnnotations() map[string]string {
	args := m.Called()
	return args.Get(0).(map[string]string)
}

func (m *MockWorkload) GetCreationTimestamp() v1.Time {
	args := m.Called()
	return v1.Time{Time: args.Get(0).(time.Time)}
}

func TestScanWorkload(t *testing.T) {
	t.Parallel()

	slog.SetLogLoggerLevel(slog.LevelDebug)

	ctx := t.Context()

	scopeCli := values.NewScope()
	scopeEnv := values.NewScope()
	config := &runtimeConfiguration{}

	scopeCli.DownscaleReplicas = values.AbsoluteReplicas(0)
	scopeCli.GracePeriod = 15 * time.Minute

	namespaceScopes := map[string]*values.Scope{
		"test-namespace": {
			DownscaleReplicas: values.AbsoluteReplicas(0),
			GracePeriod:       15 * time.Minute,
		},
	}

	namespaceMetrics := &metrics.NamespaceMetricsHolder{}

	mockClient := new(MockClient)
	mockWorkload := new(MockWorkload)

	mockWorkload.On("GetNamespace").Return("test-namespace")
	mockWorkload.On("GetName").Return("test-workload")
	mockWorkload.On("GetCreationTimestamp").Return(time.Now().Add(-scopeCli.GracePeriod))
	mockWorkload.On("GetAnnotations").Return(map[string]string{
		"downscaler/force-downtime": "true",
	})
	mockClient.On(
		"DownscaleWorkload",
		values.AbsoluteReplicas(0),
		mockWorkload,
		ctx,
		mock.AnythingOfType("*slog.Logger")).Return(metrics.NewSavedResources(0, 0),
		nil,
	)
	err := scanWorkload(
		mockWorkload,
		mockClient,
		ctx,
		values.GetDefaultScope(),
		scopeCli,
		scopeEnv,
		namespaceScopes,
		namespaceMetrics,
		config,
		workloadLogger(mockWorkload),
	)

	require.NoError(t, err)

	mockClient.AssertExpectations(t)
	mockWorkload.AssertExpectations(t)
}

func TestScaleWorkloads_WaitsForAllWorkloads(t *testing.T) {
	t.Parallel()

	var scaled atomic.Int32

	mockWorkload := new(MockWorkload)
	mockWorkload.On("GetNamespace").Return("test-namespace")
	mockWorkload.On("GetName").Return("test-workload")

	mockClient := new(MockClient)
	mockClient.On("UpscaleWorkload", mockWorkload, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) {
			time.Sleep(50 * time.Millisecond)
			scaled.Add(1)
		}).
		Return(nil)

	scaleWorkloads(
		values.ScalingDecision{Scaling: values.ScalingUp},
		[]scalable.Workload{mockWorkload, mockWorkload},
		values.Scopes{},
		&metrics.NamespaceMetricsHolder{},
		mockClient,
		t.Context(),
		&runtimeConfiguration{},
	)

	assert.Equal(t, int32(2), scaled.Load())
}
