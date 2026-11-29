package googlegemini

// validGoogleCloudProjectID validates a Google Cloud project identifier with the
// exact provider grammar: 6..30 bytes, a lowercase letter first, no trailing
// hyphen and only lowercase letters, digits or hyphens after the first byte.
//
// The validator is provider-internal and account-kind neutral. Personal
// discovery and execution depend on it to validate the project value returned by
// the upstream response, so it is owned here rather than by any account-kind
// specific connector surface.
func validGoogleCloudProjectID(value string) bool {
	if len(value) < 6 || len(value) > 30 || value[0] < 'a' || value[0] > 'z' ||
		value[len(value)-1] == '-' {
		return false
	}
	for index := 1; index < len(value); index++ {
		character := value[index]
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' ||
			character == '-' {
			continue
		}
		return false
	}
	return true
}
