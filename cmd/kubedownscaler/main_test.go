package main

import (
	"context"
	"log/slog"
<<<<<<< HEAD
=======
	"regexp"
	"sync/atomic"
>>>>>>> 3bcb422 (fix: wait for the children workloads to be scaled (#680))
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
<<<<<<< HEAD
=======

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

func TestScanWorkload_DisableWorkloadScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		filter          func(t *testing.T) util.WorkloadScopeFilter
		namespaceLabels map[string]string
		annotations     map[string]string
		wantDownscale   bool
	}{
		{
			name:            "workload scope applies when the filter is unset",
			filter:          func(*testing.T) util.WorkloadScopeFilter { return util.WorkloadScopeFilter{} },
			namespaceLabels: map[string]string{},
			annotations:     map[string]string{"downscaler/exclude": "true"},
			wantDownscale:   false,
		},
		{
			name: "workload scope applies when the namespace does not match",
			filter: func(*testing.T) util.WorkloadScopeFilter {
				return util.WorkloadScopeFilter{Namespaces: util.RegexList{regexp.MustCompile("^other-namespace$")}}
			},
			namespaceLabels: map[string]string{},
			annotations:     map[string]string{"downscaler/exclude": "true"},
			wantDownscale:   false,
		},
		{
			name: "workload scope is ignored when the namespace name matches",
			filter: func(*testing.T) util.WorkloadScopeFilter {
				return util.WorkloadScopeFilter{Namespaces: util.RegexList{regexp.MustCompile("^test-namespace$")}}
			},
			namespaceLabels: map[string]string{},
			annotations:     map[string]string{"downscaler/exclude": "true", "downscaler/downscale-replicas": "invalid"},
			wantDownscale:   true,
		},
		{
			name: "workload scope is ignored when the namespace labels match",
			filter: func(t *testing.T) util.WorkloadScopeFilter {
				t.Helper()

				filter := util.WorkloadScopeFilter{}
				require.NoError(t, filter.NamespaceSelector.Set("downscaler/workload-scope!=enabled"))

				return filter
			},
			namespaceLabels: map[string]string{},
			annotations:     map[string]string{"downscaler/exclude": "true"},
			wantDownscale:   true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()

			config := &runtimeConfiguration{}
			config.DisableWorkloadScope = test.filter(t)

			scopeNamespace := values.NewScope()
			err := scopeNamespace.GetScopeFromAnnotations(map[string]string{
				"downscaler/force-downtime":     "true",
				"downscaler/downscale-replicas": "0",
			}, noopResourceLogger{}, nil, ctx)
			require.NoError(t, err)

			namespaceScopes := map[string]*values.NamespaceScope{
				"test-namespace": {Scope: scopeNamespace, Labels: test.namespaceLabels},
			}

			mockClient := new(MockClient)
			mockWorkload := new(MockWorkload)

			mockWorkload.On("GetNamespace").Return("test-namespace")
			mockWorkload.On("GetName").Return("test-workload")
			mockWorkload.On("GetCreationTimestamp").Return(time.Now().Add(-time.Hour))
			mockWorkload.On("GetAnnotations").Return(test.annotations)

			if test.wantDownscale {
				mockClient.On(
					"DownscaleWorkload",
					values.AbsoluteReplicas(0),
					mockWorkload,
					ctx,
					mock.AnythingOfType("*slog.Logger"),
				).Return(metrics.NewSavedResources(0, 0), nil)
			}

			err = scanWorkload(
				mockWorkload,
				mockClient,
				ctx,
				values.GetDefaultScope(),
				values.NewScope(),
				values.NewScope(),
				namespaceScopes,
				&downscalePolicies{},
				&metrics.NamespaceMetricsHolder{},
				config,
				workloadLogger(mockWorkload),
			)
			require.NoError(t, err)

			mockClient.AssertExpectations(t)
		})
	}
}
>>>>>>> 3bcb422 (fix: wait for the children workloads to be scaled (#680))
