package utils

// FilterSlice filters a list based on a predicate function.
func FilterSlice[T any](slice []T, predicate func(T) bool) []T {
	valid := 0
	for _, item := range slice {
		if predicate(item) {
			valid++
		}
	}
	return slice[:valid]
}
