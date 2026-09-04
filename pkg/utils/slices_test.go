package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFilterSliceKeepsMatchingItems(t *testing.T) {
	cases := map[string]struct {
		input     []int
		predicate func(int) bool
		expected  []int
	}{
		"keeps only matches": {
			// The matching items are not at the front, so a filter that merely
			// truncates would return the wrong ones.
			input:     []int{1, 2, 3, 4, 5, 6},
			predicate: func(value int) bool { return value%2 == 0 },
			expected:  []int{2, 4, 6},
		},
		"keeps everything": {
			input:     []int{1, 2, 3},
			predicate: func(int) bool { return true },
			expected:  []int{1, 2, 3},
		},
		"keeps nothing": {
			input:     []int{1, 2, 3},
			predicate: func(int) bool { return false },
			expected:  []int{},
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, FilterSlice(testCase.input, testCase.predicate))
		})
	}
}
