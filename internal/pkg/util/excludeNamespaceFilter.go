package util

// ExcludeNamespaceFilter decides which namespaces are excluded from downscaling.
// A namespace is excluded if its name matches any of the Namespaces regexes
// or if its labels match the NamespaceSelector.
type ExcludeNamespaceFilter struct {
	// Namespaces is a list of regexes matched against the namespace name.
	Namespaces RegexList
	// NamespaceSelector is a label selector matched against the namespace labels.
	NamespaceSelector LabelSelectorValue
}

// IsExcluded checks if the namespace is excluded from downscaling.
func (f *ExcludeNamespaceFilter) IsExcluded(namespace string, namespaceLabels map[string]string) bool {
	if f == nil {
		return false
	}

	return f.Namespaces.CheckMatchesAny(namespace) || f.NamespaceSelector.Matches(namespaceLabels)
}
