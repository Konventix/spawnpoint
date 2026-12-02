/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package v1alpha1

// Game identifies the game a template or build is for.
// +kubebuilder:validation:Enum=cs2
type Game string

const (
	// GameCS2 is Counter-Strike 2 (Steam app 730).
	GameCS2 Game = "cs2"
)
