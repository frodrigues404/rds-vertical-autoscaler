package rdsx

import "testing"

func TestEvalFormula(t *testing.T) {
	vars := map[string]float64{"DBInstanceClassMemory": 2 * 1024 * 1024 * 1024, "DBInstanceVCPU": 2}
	tests := map[string]float64{
		"5000":                             5000,
		"{DBInstanceClassMemory/12582880}": 2147483648.0 / 12582880,
		"LEAST({DBInstanceClassMemory/9531392},5000)":  2147483648.0 / 9531392,
		"LEAST({DBInstanceClassMemory/9531392},100)":   100,
		"GREATEST({DBInstanceVCPU*2}, 3)":              4,
		"{DBInstanceClassMemory*3/4}/1073741824":       1.5,
		"SUM(1, 2, {DBInstanceVCPU})":                  5,
		" least( {DBInstanceClassMemory/9531392} ,5) ": 5,
	}
	for in, want := range tests {
		got, err := evalFormula(in, vars)
		if err != nil || got != want {
			t.Errorf("evalFormula(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "{DBInstanceClassMemory/0}", "{Unknown/2}", "LOG(2)", "{1+2", "1 2", "LEAST(1,2"} {
		if _, err := evalFormula(bad, vars); err == nil {
			t.Errorf("evalFormula(%q): expected error", bad)
		}
	}
}
