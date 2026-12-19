package state

func processingClassesFreed(beforeHost processingHost, before map[string]ClassCapacity, afterHost processingHost, after map[string]ClassCapacity) bool {
	for name, next := range after {
		previous, exists := before[name]
		if !exists || next.Used < previous.Used || afterHost.limit(next) > beforeHost.limit(previous) {
			return true
		}
	}
	return false
}

func processingNodeCapacityImproved(before, after *NodeState) bool {
	if after == nil {
		return false
	}
	if before == nil {
		return after.IsHealthy || after.CapProcessing || after.ProcessingMemoryBudgetBytes != nil
	}
	return (!before.IsHealthy && after.IsHealthy) || (before.IsStale && !after.IsStale) ||
		(before.OperationalMode != after.OperationalMode && after.OperationalMode == NodeModeNormal) ||
		(after.CapProcessing && !before.CapProcessing) || processingClassesFreed(before.processingHost(), before.ProcessingClasses, after.processingHost(), after.ProcessingClasses) ||
		(after.ProcessingMemoryBudgetBytes != nil && (before.ProcessingMemoryBudgetBytes == nil || *after.ProcessingMemoryBudgetBytes > *before.ProcessingMemoryBudgetBytes))
}
