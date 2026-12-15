package handlers

import (
	"frameworks/api_balancing/internal/control"
)

var viewerPlacementPreparer control.ViewerPlacementPreparer
var storedMediaPlacementPermitter control.ViewerPlacementPermitter
var storedMediaPlacementRequired bool

// SetViewerPlacementPreparer installs the policy path before listeners start.
// Clearing an installed preparer cannot restore legacy candidate selection.
func SetViewerPlacementPreparer(preparer control.ViewerPlacementPreparer) {
	viewerPlacementPreparer = preparer
}

// SetStoredMediaPlacementPermitter installs serving-policy enforcement for
// artifact playback before listeners start. Stored media keeps its storage
// ranking; this only removes destinations the tenant's policy refuses.
// Calling it requires placement from then on; clearing the permitter refuses
// stored media rather than restoring unfiltered storage candidates.
func SetStoredMediaPlacementPermitter(permitter control.ViewerPlacementPermitter) {
	storedMediaPlacementRequired = true
	storedMediaPlacementPermitter = permitter
}
