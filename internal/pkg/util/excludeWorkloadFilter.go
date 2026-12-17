package util

// ExcludeWorkloadFilter decides which workloads are excluded from downscaling.
// A workload is excluded if its name matches any of the Workloads regexes
// or if its labels match the WorkloadSelector.
type ExcludeWorkloadFilter struct {
	// Workloads is a list of regexes matched against the workload name.
	Workloads RegexList
	// WorkloadSelector is a label selector matched against the workload labels.
	WorkloadSelector LabelSelectorValue
}

// IsExcluded checks if the workload is excluded from downscaling.
func (f *ExcludeWorkloadFilter) IsExcluded(workload string, workloadLabels map[string]string) bool {
	if f == nil {
		return false
	}

	return f.Workloads.CheckMatchesAny(workload) || f.WorkloadSelector.Matches(workloadLabels)
}
