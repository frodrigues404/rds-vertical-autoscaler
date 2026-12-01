package rdsx

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"
)

func TestHasPending(t *testing.T) {
	tests := []struct {
		name string
		p    *types.PendingModifiedValues
		want bool
	}{
		{"nil", nil, false},
		{"empty", &types.PendingModifiedValues{}, false},
		{"empty slice", &types.PendingModifiedValues{ProcessorFeatures: []types.ProcessorFeature{}}, false},
		{"class", &types.PendingModifiedValues{DBInstanceClass: aws.String("db.t3.small")}, true},
		{"storage", &types.PendingModifiedValues{AllocatedStorage: aws.Int32(100)}, true},
	}
	for _, tt := range tests {
		if got := hasPending(tt.p); got != tt.want {
			t.Errorf("%s: hasPending = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestConnectionParameter(t *testing.T) {
	for engine, want := range map[string]string{
		"postgres": "max_connections", "mysql": "max_connections",
		"oracle-ee": "processes", "oracle-se2": "processes",
	} {
		if got := ConnectionParameter(engine); got != want {
			t.Errorf("ConnectionParameter(%q) = %q, want %q", engine, got, want)
		}
	}
}
