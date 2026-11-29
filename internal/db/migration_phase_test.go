package db

import "testing"

func TestMigrationPhaseSelection(t *testing.T) {
	tests := []struct {
		phase    MigrationPhase
		name     string
		platform bool
		want     bool
	}{
		{MigrationPhaseAll, "111_registry_contract.sql", true, true},
		{MigrationPhaseExpand, "110_security_boundary_repairs.sql", true, true},
		{MigrationPhaseExpand, "111_registry_contract.sql", true, false},
		{MigrationPhaseContract, "110_security_boundary_repairs.sql", true, false},
		{MigrationPhaseContract, "111_registry_contract.sql", true, true},
		{MigrationPhaseExpand, "0019_schema_reader_usage.sql", false, true},
		{MigrationPhaseContract, "0019_schema_reader_usage.sql", false, false},
	}
	for _, tt := range tests {
		if got := PhaseIncludes(tt.phase, tt.name, tt.platform); got != tt.want {
			t.Errorf("PhaseIncludes(%q, %q, %t) = %t, want %t", tt.phase, tt.name, tt.platform, got, tt.want)
		}
	}
}

func TestParseMigrationPhase(t *testing.T) {
	for raw, want := range map[string]MigrationPhase{
		"": MigrationPhaseAll, "all": MigrationPhaseAll,
		"expand": MigrationPhaseExpand, "contract": MigrationPhaseContract,
	} {
		got, err := ParseMigrationPhase(raw)
		if err != nil || got != want {
			t.Fatalf("ParseMigrationPhase(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	if _, err := ParseMigrationPhase("later"); err == nil {
		t.Fatal("unknown phase accepted")
	}
}
