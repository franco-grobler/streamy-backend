package utils

// FilterSlice filters a list based on a predicate function.
// The returned slice shares the backing array of the input, which is
// rewritten in place, so the input must not be used afterwards.
func FilterSlice[T any](slice []T, predicate func(T) bool) []T {
	valid := 0
	for _, item := range slice {
		if predicate(item) {
			slice[valid] = item
			valid++
		}
	}
	return slice[:valid]
}
