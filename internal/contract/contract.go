// Package contract binds the Tier 2 formal proof to the implementation.
//
// verify/z3/id_mapping.py proves the id-translation obligations of handoff.md
// over an abstract model of the allocator in internal/core/ids.go: that
// (ServerID, DAPID) -> VirtualID is injective, that it is exactly reversible,
// and that the counter discipline making it so is monotonic and never
// reissues a value.
//
// A proof about a model is worth nothing if the implementation silently drifts
// from the model, so this package closes that gap mechanically. It is the only
// place that reads core.json, and it lives OUTSIDE internal/core on purpose:
// decoding JSON is Imperative Shell work, and internal/core/purity_test.go
// forbids encoding/json there. The Functional Core stays pure; the assertion
// that the Core matches its proof is an I/O-adjacent concern and lives here.
//
// The direction of the dependency matters: the script is the source of truth
// for the constants, internal/core is the source of truth for the behaviour,
// and the test fails if they disagree. Regenerate the contract with:
//
//	uv run --with z3-solver verify/z3/id_mapping.py --emit
package contract

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// Document is the machine-readable record of what Tier 2 proved.
type Document struct {
	GeneratedBy string            `json:"generated_by"`
	Note        string            `json:"note"`
	Z3Version   string            `json:"z3_version"`
	Constants   Constants         `json:"constants"`
	Proved      map[string]bool   `json:"proved"`
	Obligations map[string]string `json:"obligations"`
}

// Constants mirrors the constants block of core.json. These are the values the
// proof was carried out with, so every one of them must equal the value
// compiled into internal/core or the proof is about some other allocator.
type Constants struct {
	MaxServers            int            `json:"max_servers"`
	KindCount             int            `json:"kind_count"`
	Int32Min              int64          `json:"int32_min"`
	Int32Max              int64          `json:"int32_max"`
	VirtualIDZeroReserved bool           `json:"virtual_id_zero_reserved"`
	EpochZeroReserved     bool           `json:"epoch_zero_reserved"`
	Kinds                 map[string]int `json:"kinds"`
}

//go:embed core.json
var contractJSON []byte

// Load decodes the embedded Tier 2 contract.
//
// It is a function rather than a package-level variable so that a decode
// failure is reported by the caller that cares about it, in a test, rather
// than as an init-time panic in any program that happens to link the package.
func Load() (Document, error) {
	var d Document
	if err := json.Unmarshal(contractJSON, &d); err != nil {
		return Document{}, fmt.Errorf("contract: decode embedded Tier 2 contract: %w", err)
	}
	return d, nil
}
