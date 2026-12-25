package util

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegexListEmptySetMatchesNothing(t *testing.T) {
	t.Parallel()

	var list RegexList

	require.NoError(t, list.Set(""))
	require.False(t, list.CheckMatchesAny("anything"))
}
