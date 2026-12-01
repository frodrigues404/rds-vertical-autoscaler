// Package classes models RDS instance classes (db.<family>.<size>) and the
// size ladder used for vertical scaling.
package classes

import (
	"fmt"
	"strconv"
	"strings"
)

// sizes is the ordered ladder of instance sizes. Not every family offers every
// size; orderability is confirmed against the RDS API before scaling.
var sizes = []string{
	"micro", "small", "medium", "large", "xlarge",
	"2xlarge", "4xlarge", "8xlarge", "12xlarge", "16xlarge",
	"24xlarge", "32xlarge", "48xlarge",
}

var sizeRank = func() map[string]int {
	m := make(map[string]int, len(sizes))
	for i, s := range sizes {
		m[s] = i
	}
	return m
}()

// memPerVCPU is the GiB of memory per vCPU for supported non-burstable families.
var memPerVCPU = map[string]float64{
	"m5": 4, "m5d": 4, "m6g": 4, "m6gd": 4, "m6i": 4, "m6id": 4, "m7g": 4, "m7i": 4, "m8g": 4,
	"r5": 8, "r5b": 8, "r5d": 8, "r6g": 8, "r6gd": 8, "r6i": 8, "r6id": 8, "r7g": 8, "r7i": 8, "r8g": 8,
	"x2g": 16,
}

// burstable holds the specs of burstable families, which do not follow a fixed ratio.
var burstable = map[string]Spec{
	"micro":   {VCPU: 2, MemoryGiB: 1},
	"small":   {VCPU: 2, MemoryGiB: 2},
	"medium":  {VCPU: 2, MemoryGiB: 4},
	"large":   {VCPU: 2, MemoryGiB: 8},
	"xlarge":  {VCPU: 4, MemoryGiB: 16},
	"2xlarge": {VCPU: 8, MemoryGiB: 32},
}

var burstableFamilies = map[string]bool{"t3": true, "t4g": true}

// Spec describes the compute capacity of a class.
type Spec struct {
	VCPU      int
	MemoryGiB float64
}

// MemoryBytes returns the class memory in bytes.
func (s Spec) MemoryBytes() float64 { return s.MemoryGiB * 1024 * 1024 * 1024 }

// Class is a parsed RDS instance class.
type Class struct {
	Family string
	Size   string
}

// Parse parses a class name such as "db.r6g.large".
func Parse(name string) (Class, error) {
	parts := strings.Split(name, ".")
	if len(parts) != 3 || parts[0] != "db" {
		return Class{}, fmt.Errorf("invalid instance class %q", name)
	}
	c := Class{Family: parts[1], Size: parts[2]}
	if _, ok := sizeRank[c.Size]; !ok {
		return Class{}, fmt.Errorf("unknown size in instance class %q", name)
	}
	if _, err := c.Spec(); err != nil {
		return Class{}, err
	}
	return c, nil
}

// String returns the RDS class name.
func (c Class) String() string { return "db." + c.Family + "." + c.Size }

// Rank is the position of the class size in the ladder.
func (c Class) Rank() int { return sizeRank[c.Size] }

// Spec returns the vCPU and memory of the class.
func (c Class) Spec() (Spec, error) {
	if burstableFamilies[c.Family] {
		s, ok := burstable[c.Size]
		if !ok {
			return Spec{}, fmt.Errorf("unsupported size for burstable class %s", c)
		}
		return s, nil
	}
	ratio, ok := memPerVCPU[c.Family]
	if !ok {
		return Spec{}, fmt.Errorf("unsupported instance family %q", c.Family)
	}
	vcpu, err := vcpus(c.Size)
	if err != nil {
		return Spec{}, fmt.Errorf("unsupported size for class %s: %w", c, err)
	}
	return Spec{VCPU: vcpu, MemoryGiB: float64(vcpu) * ratio}, nil
}

func vcpus(size string) (int, error) {
	switch size {
	case "large":
		return 2, nil
	case "xlarge":
		return 4, nil
	}
	n, ok := strings.CutSuffix(size, "xlarge")
	if !ok {
		return 0, fmt.Errorf("size %q not available", size)
	}
	mult, err := strconv.Atoi(n)
	if err != nil {
		return 0, fmt.Errorf("size %q not available", size)
	}
	return 4 * mult, nil
}

// Step walks the ladder from c in the given direction (+1 up, -1 down) and
// returns the first class of the same family accepted by accept.
func Step(c Class, dir int, accept func(Class) bool) (Class, bool) {
	for r := c.Rank() + dir; r >= 0 && r < len(sizes); r += dir {
		next := Class{Family: c.Family, Size: sizes[r]}
		if _, err := next.Spec(); err != nil {
			continue
		}
		if accept == nil || accept(next) {
			return next, true
		}
	}
	return Class{}, false
}
