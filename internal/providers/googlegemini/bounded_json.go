package googlegemini

import "bytes"

// boundedJSONParser is the provider-internal bounded JSON reader shared by the
// Google adapter decoders. It owns generic token and string-byte accounting,
// strict scalar parsing, completion and zeroization of borrowed string bytes; it
// carries no account-kind, schema or endpoint knowledge. Each decoder supplies its
// own exact bounds through newBoundedJSONParser.
type boundedJSONParser struct {
	jsonByteParser
	tokens           int
	tokenLimit       int
	stringBytes      int
	stringBytesLimit int
}

func newBoundedJSONParser(input []byte, tokenLimit, stringBytesLimit int) boundedJSONParser {
	return boundedJSONParser{
		jsonByteParser:   jsonByteParser{input: input},
		tokenLimit:       tokenLimit,
		stringBytesLimit: stringBytesLimit,
	}
}

func (parser *boundedJSONParser) countToken() bool {
	parser.tokens++
	return parser.tokens <= parser.tokenLimit
}

func (parser *boundedJSONParser) string() ([]byte, bool) {
	if !parser.countToken() {
		return nil, false
	}
	value, ok := parser.parseString()
	if !ok || len(value) > parser.stringBytesLimit-parser.stringBytes {
		clear(value)
		return nil, false
	}
	parser.stringBytes += len(value)
	return value, true
}

func (parser *boundedJSONParser) boolean() (bool, bool) {
	if !parser.countToken() {
		return false, false
	}
	if parser.offset+4 <= len(parser.input) && bytes.Equal(parser.input[parser.offset:parser.offset+4], []byte("true")) {
		parser.offset += 4
		return true, true
	}
	if parser.offset+5 <= len(parser.input) && bytes.Equal(parser.input[parser.offset:parser.offset+5], []byte("false")) {
		parser.offset += 5
		return false, true
	}
	return false, false
}

func (parser *boundedJSONParser) uint64(allowZero bool) (uint64, bool) {
	if !parser.countToken() || parser.offset >= len(parser.input) {
		return 0, false
	}
	if parser.input[parser.offset] == '0' {
		parser.offset++
		return 0, allowZero
	}
	if parser.input[parser.offset] < '1' || parser.input[parser.offset] > '9' {
		return 0, false
	}
	var value uint64
	for parser.offset < len(parser.input) && parser.input[parser.offset] >= '0' && parser.input[parser.offset] <= '9' {
		digit := uint64(parser.input[parser.offset] - '0')
		if value > (^uint64(0)-digit)/10 {
			return 0, false
		}
		value = value*10 + digit
		parser.offset++
	}
	return value, value > 0
}

func (parser *boundedJSONParser) complete() bool {
	parser.skipWhitespace()
	return parser.offset == len(parser.input)
}
