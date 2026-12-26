package scalable

import "testing"

func TestValidateResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		resources []string
		wantErr   bool
	}{
		{
			name:      "default resources",
			resources: []string{"deployments"},
			wantErr:   false,
		},
		{
			name:      "applications only",
			resources: []string{"applications"},
			wantErr:   false,
		},
		{
			name:      "applications gitops only",
			resources: []string{"applications:gitops"},
			wantErr:   false,
		},
		{
			name:      "applications and applications gitops",
			resources: []string{"applications", "applications:gitops"},
			wantErr:   true,
		},
		{
			name:      "applications and applications gitops among others",
			resources: []string{"deployments", "applications:gitops", "applications"},
			wantErr:   true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateResources(test.resources)
			if (err != nil) != test.wantErr {
				t.Fatalf("ValidateResources(%v) error = %v, wantErr %v", test.resources, err, test.wantErr)
			}
		})
	}
}
