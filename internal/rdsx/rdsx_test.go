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

func TestBaselineIOPS(t *testing.T) {
	for _, tt := range []struct {
		storage string
		gib     int32
		iops    int32
		want    float64
	}{
		{"gp2", 20, 0, 100},      // minimum
		{"gp2", 500, 0, 1500},    // 3 per GiB
		{"gp2", 30000, 0, 64000}, // maximum
		{"gp3", 20, 3000, 3000},  // RDS reports the gp3 baseline
		{"gp3", 400, 12000, 12000},
		{"io2", 100, 5000, 5000},
	} {
		got, err := BaselineIOPS(Instance{StorageType: tt.storage, AllocatedStorage: tt.gib, IOPS: tt.iops})
		if err != nil || got != tt.want {
			t.Errorf("%s %d GiB %d IOPS: got %v, %v; want %v", tt.storage, tt.gib, tt.iops, got, err, tt.want)
		}
	}
	if _, err := BaselineIOPS(Instance{StorageType: "standard", AllocatedStorage: 100}); err == nil {
		t.Error("magnetic storage: expected error")
	}
}
