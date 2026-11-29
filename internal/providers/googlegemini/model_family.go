package googlegemini

// asciiLower lowercases an ASCII model identifier without allocating a unicode
// mapping table.
func asciiLower(value string) string {
	result := []byte(value)
	for index, character := range result {
		if character >= 'A' && character <= 'Z' {
			result[index] += 'a' - 'A'
		}
	}
	return string(result)
}
