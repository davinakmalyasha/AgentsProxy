package db

import "strings"

// MigrationPhase separates backward-compatible schema expansion from
// contract changes that require the new binary to be serving first.
type MigrationPhase string

const (
	MigrationPhaseAll      MigrationPhase = "all"
	MigrationPhaseExpand   MigrationPhase = "expand"
	MigrationPhaseContract MigrationPhase = "contract"
)

// ParseMigrationPhase validates the CLI/workflow phase value.
func ParseMigrationPhase(raw string) (MigrationPhase, error) {
	switch MigrationPhase(strings.ToLower(strings.TrimSpace(raw))) {
	case "", MigrationPhaseAll:
		return MigrationPhaseAll, nil
	case MigrationPhaseExpand:
		return MigrationPhaseExpand, nil
	case MigrationPhaseContract:
		return MigrationPhaseContract, nil
	default:
		return "", &MigrationPhaseError{Phase: raw}
	}
}

// MigrationPhaseError is returned for an unknown phase.
type MigrationPhaseError struct{ Phase string }

func (e *MigrationPhaseError) Error() string {
	return "migration phase must be all, expand, or contract; got " + e.Phase
}

// IsContractMigration identifies the small set of migrations that must run
// only after the compatible binary is live. Keep this list explicit: a broad
// filename convention could accidentally defer a security fix.
func IsContractMigration(name string) bool {
	return name == "111_registry_contract.sql"
}

// PhaseIncludes reports whether a platform migration belongs to a phase.
// Project migrations are always part of expand/all because project code and
// schema ship together and there is no rolling project binary.
func PhaseIncludes(phase MigrationPhase, name string, platform bool) bool {
	if !platform {
		return phase == MigrationPhaseAll || phase == MigrationPhaseExpand
	}
	switch phase {
	case MigrationPhaseAll:
		return true
	case MigrationPhaseExpand:
		return !IsContractMigration(name)
	case MigrationPhaseContract:
		return IsContractMigration(name)
	default:
		return false
	}
}
