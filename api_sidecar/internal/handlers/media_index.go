package handlers

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// mediaIndexRules holds the index rules this node's MistServer advertises, by file extension.
var mediaIndexRules atomic.Pointer[map[string]mist.IndexRule]

// setMediaIndexRules records the rules of a successful read of Mist's inventory.
func setMediaIndexRules(rules map[string]mist.IndexRule) {
	if rules != nil {
		mediaIndexRules.Store(&rules)
	}
}

// mediaIndexRule returns the rule for a media file, or false when its format's index has no version.
func mediaIndexRule(mediaPath string) (mist.IndexRule, bool) {
	rules := mediaIndexRules.Load()
	if rules == nil {
		return mist.IndexRule{}, false
	}
	rule, ok := (*rules)[strings.ToLower(strings.TrimPrefix(filepath.Ext(mediaPath), "."))]
	return rule, ok
}

// localIndexVersion returns the version of the index at dtshPath, or nil when its format has no
// version on this node's MistServer or the index cannot be read.
func localIndexVersion(dtshPath string) *int64 {
	rule, ok := mediaIndexRule(strings.TrimSuffix(dtshPath, ".dtsh"))
	if !ok {
		return nil
	}
	version, err := dtsh.VersionFile(dtshPath, rule.Field)
	if err != nil {
		if monitorLogger != nil {
			monitorLogger.WithError(err).WithField("dtsh_path", dtshPath).Warn("Could not read the version of a local .dtsh index")
		}
		return nil
	}
	return &version
}

// reportedMediaIndexRules lists the rules for the node report, in a stable order.
func reportedMediaIndexRules() []*ipcpb.MediaIndexRule {
	rules := mediaIndexRules.Load()
	if rules == nil {
		return nil
	}
	out := make([]*ipcpb.MediaIndexRule, 0, len(*rules))
	for format, rule := range *rules {
		out = append(out, &ipcpb.MediaIndexRule{Format: format, Version: rule.Version})
	}
	slices.SortFunc(out, func(a, b *ipcpb.MediaIndexRule) int { return cmp.Compare(a.GetFormat(), b.GetFormat()) })
	return out
}
