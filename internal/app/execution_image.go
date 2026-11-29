package app

import (
	"net/url"
	"strings"
	"unicode/utf8"
)

// ExecutionImage holds validated, immutable input. The private indirection keeps
// the payload opaque when a containing request is formatted by reflection.
type ExecutionImage struct{ payload *executionImagePayload }

type executionImagePayload struct {
	mimeType string
	base64   string
	remote   string
}

// ParseExecutionImage validates the image reference without decoding its data
// or making a network request. String slices share the caller's immutable data.
func ParseExecutionImage(value string) (ExecutionImage, error) {
	if len(value) >= len("data:") && strings.EqualFold(value[:len("data:")], "data:") {
		mimeType, data, ok := parseImageDataURL(value[len("data:"):])
		if ok {
			return ExecutionImage{payload: &executionImagePayload{mimeType: mimeType, base64: data}}, nil
		}
	} else if validRemoteImageURL(value) {
		return ExecutionImage{payload: &executionImagePayload{remote: value}}, nil
	}
	return ExecutionImage{}, executionError("invalid_image")
}

func (image ExecutionImage) Inline() (mimeType, base64 string, ok bool) {
	if image.payload == nil || image.payload.mimeType == "" {
		return "", "", false
	}
	return image.payload.mimeType, image.payload.base64, true
}

func (image ExecutionImage) URL() (string, bool) {
	if image.payload == nil || image.payload.remote == "" {
		return "", false
	}
	return image.payload.remote, true
}

func (image ExecutionImage) Validate() error {
	if image.payload == nil {
		return executionError("invalid_image")
	}
	return nil
}

func (ExecutionImage) String() string   { return "[redacted image]" }
func (ExecutionImage) GoString() string { return "[redacted image]" }

func parseImageDataURL(value string) (string, string, bool) {
	header, data, ok := strings.Cut(value, ",")
	if !ok || len(header) <= len(";base64") || !strings.EqualFold(header[len(header)-len(";base64"):], ";base64") {
		return "", "", false
	}
	mimeType, parameters, more := strings.Cut(header[:len(header)-len(";base64")], ";")
	major, minor, ok := strings.Cut(mimeType, "/")
	if !ok || !strings.EqualFold(major, "image") || !validMediaTypeName(major) || !validMediaTypeName(minor) {
		return "", "", false
	}
	for more {
		var parameter string
		parameter, parameters, more = strings.Cut(parameters, ";")
		attribute, value, present := strings.Cut(parameter, "=")
		if !present || !validImageParameterToken(attribute) || !validImageParameterToken(value) {
			return "", "", false
		}
	}
	if !validImageBase64(data) {
		return "", "", false
	}
	return mimeType, data, true
}

func asciiAlphanumeric(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

// RFC 6838 restricted-name, shared by type and subtype.
func validMediaTypeName(name string) bool {
	if len(name) == 0 || len(name) > 127 || !asciiAlphanumeric(name[0]) {
		return false
	}
	for index := 1; index < len(name); index++ {
		if !asciiAlphanumeric(name[index]) && strings.IndexByte("!#$&-^_.+", name[index]) < 0 {
			return false
		}
	}
	return true
}

// Data URL parameters use MIME tokens or URL escapes for special characters.
func validImageParameterToken(token string) bool {
	if token == "" {
		return false
	}
	for index := 0; index < len(token); index++ {
		value := token[index]
		if value == '%' && validPercentEscape(token[index:]) {
			index += 2
			continue
		}
		if !asciiAlphanumeric(value) && strings.IndexByte("!$&'*+-._~", value) < 0 {
			return false
		}
	}
	return true
}

func validPercentEscape(value string) bool {
	return len(value) >= 3 && asciiHex(value[1]) && asciiHex(value[2])
}

func asciiHex(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'A' && value <= 'F' || value >= 'a' && value <= 'f'
}

func validImageBase64(data string) bool {
	if len(data) == 0 || len(data)%4 != 0 {
		return false
	}
	end := len(data)
	if data[end-1] == '=' {
		end--
		if data[end-1] == '=' {
			end--
		}
	}
	var digit int
	for index := range end {
		digit = imageBase64Digit(data[index])
		if digit < 0 {
			return false
		}
	}
	// The unused bits of the final digit must be zero for canonical padding.
	switch len(data) - end {
	case 1:
		return digit&3 == 0
	case 2:
		return digit&15 == 0
	default:
		return true
	}
}

func imageBase64Digit(value byte) int {
	switch {
	case value >= 'A' && value <= 'Z':
		return int(value - 'A')
	case value >= 'a' && value <= 'z':
		return int(value-'a') + 26
	case value >= '0' && value <= '9':
		return int(value-'0') + 52
	case value == '+':
		return 62
	case value == '/':
		return 63
	default:
		return -1
	}
}

func validRemoteImageURL(value string) bool {
	if len(value) > 8*1024 || !utf8.ValidString(value) {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character <= ' ' || character == 0x7f || strings.IndexByte("\"<>\\^`{|}", character) >= 0 {
			return false
		}
		if character == '%' {
			if !validPercentEscape(value[index:]) {
				return false
			}
			index += 2
		}
	}
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Hostname() != ""
}
