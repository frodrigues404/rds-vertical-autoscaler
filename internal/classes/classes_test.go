package classes

import "testing"

func TestParseAndSpec(t *testing.T) {
	tests := []struct {
		name    string
		vcpu    int
		mem     float64
		wantErr bool
	}{
		{"db.r6g.large", 2, 16, false},
		{"db.r6g.4xlarge", 16, 128, false},
		{"db.m5.24xlarge", 96, 384, false},
		{"db.t4g.micro", 2, 1, false},
		{"db.t3.2xlarge", 8, 32, false},
		{"db.x2g.xlarge", 4, 64, false},
		{"db.m5.medium", 0, 0, true},
		{"db.z1d.large", 0, 0, true},
		{"r6g.large", 0, 0, true},
		{"db.r6g.huge", 0, 0, true},
	}
	for _, tt := range tests {
		c, err := Parse(tt.name)
		if (err != nil) != tt.wantErr {
			t.Fatalf("Parse(%q) err = %v, wantErr %v", tt.name, err, tt.wantErr)
		}
		if err != nil {
			continue
		}
		s, _ := c.Spec()
		if s.VCPU != tt.vcpu || s.MemoryGiB != tt.mem {
			t.Errorf("%s spec = %+v, want %d vCPU %v GiB", tt.name, s, tt.vcpu, tt.mem)
		}
		if c.String() != tt.name {
			t.Errorf("String() = %q, want %q", c.String(), tt.name)
		}
	}
}

func TestStep(t *testing.T) {
	c, _ := Parse("db.r6g.xlarge")

	up, ok := Step(c, +1, nil)
	if !ok || up.String() != "db.r6g.2xlarge" {
		t.Errorf("step up = %s, %v", up, ok)
	}
	down, ok := Step(c, -1, nil)
	if !ok || down.String() != "db.r6g.large" {
		t.Errorf("step down = %s, %v", down, ok)
	}
	// Non-burstable families have no size below large.
	if got, ok := Step(down, -1, nil); ok {
		t.Errorf("step below large = %s, want none", got)
	}
	// Skips rejected sizes.
	skip, ok := Step(c, +1, func(n Class) bool { return n.Size != "2xlarge" })
	if !ok || skip.String() != "db.r6g.4xlarge" {
		t.Errorf("step skipping 2xlarge = %s, %v", skip, ok)
	}
	if got, ok := Step(c, +1, func(Class) bool { return false }); ok {
		t.Errorf("step with nothing accepted = %s, want none", got)
	}
}
