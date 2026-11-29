package googlegemini

import (
	"bytes"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const credentialVersion uint32 = 1

const credentialPayloadLimit = 65_536

type CredentialCodec struct{}

func NewCredentialCodec() *CredentialCodec { return &CredentialCodec{} }

func (*CredentialCodec) Encode(
	account accounts.Account,
	value app.ProviderCredential,
) (*app.EncodedCredential, error) {
	credential, ok := value.(*Credential)
	if !ok || credential == nil || validateContext(account, credential) != nil {
		return nil, credentialError()
	}

	payload, err := marshalCredential(credential)
	if err != nil {
		return nil, credentialError()
	}
	defer clear(payload)
	encoded, err := app.NewEncodedCredential(credentialVersion, payload)
	if err != nil {
		return nil, credentialError()
	}
	return encoded, nil
}

func (*CredentialCodec) Decode(
	account accounts.Account,
	encoded *app.EncodedCredential,
) (app.ProviderCredential, error) {
	if account.Validate() != nil || encoded == nil || encoded.Version() != credentialVersion || encoded.Validate() != nil {
		return nil, credentialError()
	}
	var credential *Credential
	err := encoded.UsePayload(func(payload []byte) error {
		decoded, decodeErr := decodeCredentialPayload(payload)
		if decodeErr != nil {
			return credentialError()
		}
		credential = decoded
		return nil
	})
	if err != nil || credential == nil {
		return nil, credentialError()
	}
	if validateContext(account, credential) != nil {
		credential.clear()
		return nil, credentialError()
	}
	return credential, nil
}

func (*CredentialCodec) Validate(account accounts.Account, value app.ProviderCredential) error {
	credential, ok := value.(*Credential)
	if !ok || credential == nil {
		return credentialError()
	}
	return validateContext(account, credential)
}

func validateContext(account accounts.Account, credential *Credential) error {
	if account.Validate() != nil || credential.validateStored() != nil || account.ProviderID.String() != providerIDValue {
		return credentialError()
	}
	expectedProfile, ok := profileForKind(account.Kind)
	if !ok || credential.profileID != expectedProfile {
		return credentialError()
	}
	if account.Kind.String() == personalKind && account.ScopeKey.String() != personalScope {
		return credentialError()
	}
	derived, err := accounts.DeriveAccountID(
		account.ProviderID,
		account.Kind,
		credential.subject,
		account.ScopeKey,
	)
	if err != nil || derived != account.ID {
		return credentialError()
	}
	return nil
}

type credentialPayload struct {
	subject        string
	profileID      string
	profileVersion string
	refreshToken   []byte
}

func decodeCredentialPayload(payload []byte) (*Credential, error) {
	if len(payload) > credentialPayloadLimit || !utf8.Valid(payload) {
		return nil, credentialError()
	}
	parser := jsonByteParser{input: payload}
	parser.skipWhitespace()
	if !parser.take('{') {
		return nil, credentialError()
	}

	decoded := credentialPayload{}
	defer func() { clear(decoded.refreshToken) }()
	var seen uint8
	parser.skipWhitespace()
	if parser.peek('}') {
		return nil, credentialError()
	}
	for {
		keyBytes, ok := parser.parseString()
		if !ok {
			return nil, credentialError()
		}
		field, bit, ok := credentialField(keyBytes)
		clear(keyBytes)
		if !ok || seen&bit != 0 {
			return nil, credentialError()
		}
		seen |= bit
		parser.skipWhitespace()
		if !parser.take(':') {
			return nil, credentialError()
		}
		parser.skipWhitespace()
		value, ok := parser.parseString()
		if !ok {
			return nil, credentialError()
		}
		switch field {
		case fieldSubject:
			decoded.subject = string(value)
			clear(value)
		case fieldProfileID:
			decoded.profileID = string(value)
			clear(value)
		case fieldProfileVersion:
			decoded.profileVersion = string(value)
			clear(value)
		case fieldRefreshToken:
			decoded.refreshToken = value
		}
		parser.skipWhitespace()
		if parser.take('}') {
			break
		}
		if !parser.take(',') {
			return nil, credentialError()
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return nil, credentialError()
		}
	}
	parser.skipWhitespace()
	if parser.offset != len(parser.input) {
		return nil, credentialError()
	}
	if seen != 0x0f || decoded.subject == "" || decoded.profileID == "" ||
		decoded.profileVersion == "" || !validRefreshToken(decoded.refreshToken) {
		return nil, credentialError()
	}
	subject, err := accounts.ParseProviderIdentityKey(decoded.subject)
	if err != nil {
		return nil, credentialError()
	}
	credential := &Credential{
		subject:        subject,
		profileID:      decoded.profileID,
		profileVersion: decoded.profileVersion,
		refreshToken:   bytes.Clone(decoded.refreshToken),
	}
	return credential, nil
}

type credentialFieldID uint8

const (
	fieldSubject credentialFieldID = iota + 1
	fieldProfileID
	fieldProfileVersion
	fieldRefreshToken
)

func credentialField(key []byte) (credentialFieldID, uint8, bool) {
	switch {
	case bytes.Equal(key, []byte("subject")):
		return fieldSubject, 1 << 0, true
	case bytes.Equal(key, []byte("profile_id")):
		return fieldProfileID, 1 << 1, true
	case bytes.Equal(key, []byte("profile_version")):
		return fieldProfileVersion, 1 << 2, true
	case bytes.Equal(key, []byte("refresh_token")):
		return fieldRefreshToken, 1 << 3, true
	default:
		return 0, 0, false
	}
}

func marshalCredential(credential *Credential) ([]byte, error) {
	if credential.validateStoredBase() != nil {
		return nil, credentialError()
	}
	capacity := len(credential.refreshToken) + 256
	if capacity > credentialPayloadLimit {
		capacity = credentialPayloadLimit
	}
	encoded := make([]byte, 0, capacity)
	var ok bool
	if encoded, ok = appendLiteral(encoded, `{"subject":`); !ok {
		return nil, credentialError()
	}
	if encoded, ok = appendJSONString(encoded, []byte(credential.subject.String())); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendLiteral(encoded, `,"profile_id":`); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendJSONString(encoded, []byte(credential.profileID)); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendLiteral(encoded, `,"profile_version":`); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendJSONString(encoded, []byte(credential.profileVersion)); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendLiteral(encoded, `,"refresh_token":`); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendJSONString(encoded, credential.refreshToken); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	if encoded, ok = appendByte(encoded, '}'); !ok {
		clear(encoded)
		return nil, credentialError()
	}
	return encoded, nil
}

type jsonByteParser struct {
	input  []byte
	offset int
}

func (parser *jsonByteParser) skipWhitespace() {
	for parser.offset < len(parser.input) {
		switch parser.input[parser.offset] {
		case ' ', '\t', '\n', '\r':
			parser.offset++
		default:
			return
		}
	}
}

func (parser *jsonByteParser) peek(value byte) bool {
	return parser.offset < len(parser.input) && parser.input[parser.offset] == value
}

func (parser *jsonByteParser) take(value byte) bool {
	if !parser.peek(value) {
		return false
	}
	parser.offset++
	return true
}

func (parser *jsonByteParser) parseString() ([]byte, bool) {
	if !parser.take('"') {
		return nil, false
	}
	decoded := make([]byte, 0, 64)
	fail := func() ([]byte, bool) {
		clear(decoded)
		return nil, false
	}
	for parser.offset < len(parser.input) {
		value := parser.input[parser.offset]
		parser.offset++
		switch value {
		case '"':
			return decoded, true
		case '\\':
			if parser.offset >= len(parser.input) {
				return fail()
			}
			escape := parser.input[parser.offset]
			parser.offset++
			switch escape {
			case '"', '\\', '/':
				if !appendDecodedByte(&decoded, escape) {
					return fail()
				}
			case 'b':
				if !appendDecodedByte(&decoded, '\b') {
					return fail()
				}
			case 'f':
				if !appendDecodedByte(&decoded, '\f') {
					return fail()
				}
			case 'n':
				if !appendDecodedByte(&decoded, '\n') {
					return fail()
				}
			case 'r':
				if !appendDecodedByte(&decoded, '\r') {
					return fail()
				}
			case 't':
				if !appendDecodedByte(&decoded, '\t') {
					return fail()
				}
			case 'u':
				if !parser.appendUnicodeEscape(&decoded) {
					return fail()
				}
			default:
				return fail()
			}
		default:
			if value < 0x20 {
				return fail()
			}
			if value < utf8.RuneSelf {
				if !appendDecodedByte(&decoded, value) {
					return fail()
				}
				continue
			}
			parser.offset--
			_, size := utf8.DecodeRune(parser.input[parser.offset:])
			if size == 1 {
				return fail()
			}
			if len(decoded)+size > credentialPayloadLimit {
				return fail()
			}
			decoded = append(decoded, parser.input[parser.offset:parser.offset+size]...)
			parser.offset += size
		}
	}
	return fail()
}

func (parser *jsonByteParser) appendUnicodeEscape(decoded *[]byte) bool {
	first, ok := parser.takeHexQuad()
	if !ok || first >= 0xdc00 && first <= 0xdfff {
		return false
	}
	value := rune(first)
	if first >= 0xd800 && first <= 0xdbff {
		if parser.offset+2 > len(parser.input) || parser.input[parser.offset] != '\\' ||
			parser.input[parser.offset+1] != 'u' {
			return false
		}
		parser.offset += 2
		second, ok := parser.takeHexQuad()
		if !ok || second < 0xdc00 || second > 0xdfff {
			return false
		}
		value = 0x10000 + (rune(first)-0xd800)<<10 + rune(second) - 0xdc00
	}
	var encoded [utf8.UTFMax]byte
	size := utf8.EncodeRune(encoded[:], value)
	if len(*decoded)+size > credentialPayloadLimit {
		return false
	}
	*decoded = append(*decoded, encoded[:size]...)
	clear(encoded[:])
	return true
}

func (parser *jsonByteParser) takeHexQuad() (uint16, bool) {
	if parser.offset+4 > len(parser.input) {
		return 0, false
	}
	var value uint16
	for count := 0; count < 4; count++ {
		digit, ok := hexValue(parser.input[parser.offset])
		if !ok {
			return 0, false
		}
		parser.offset++
		value = value<<4 | uint16(digit)
	}
	return value, true
}

func hexValue(value byte) (byte, bool) {
	switch {
	case value >= '0' && value <= '9':
		return value - '0', true
	case value >= 'a' && value <= 'f':
		return value - 'a' + 10, true
	case value >= 'A' && value <= 'F':
		return value - 'A' + 10, true
	default:
		return 0, false
	}
}

func appendDecodedByte(destination *[]byte, value byte) bool {
	if len(*destination) >= credentialPayloadLimit {
		return false
	}
	*destination = append(*destination, value)
	return true
}

func appendJSONString(destination, value []byte) ([]byte, bool) {
	if !utf8.Valid(value) {
		return destination, false
	}
	var ok bool
	if destination, ok = appendByte(destination, '"'); !ok {
		return destination, false
	}
	const hexadecimal = "0123456789abcdef"
	for index := 0; index < len(value); {
		current := value[index]
		if current < utf8.RuneSelf {
			index++
			switch current {
			case '"', '\\':
				destination, ok = appendBytes(destination, []byte{'\\', current})
			case '\b':
				destination, ok = appendBytes(destination, []byte(`\b`))
			case '\f':
				destination, ok = appendBytes(destination, []byte(`\f`))
			case '\n':
				destination, ok = appendBytes(destination, []byte(`\n`))
			case '\r':
				destination, ok = appendBytes(destination, []byte(`\r`))
			case '\t':
				destination, ok = appendBytes(destination, []byte(`\t`))
			default:
				if current < 0x20 || current == '<' || current == '>' || current == '&' {
					escaped := []byte{'\\', 'u', '0', '0', hexadecimal[current>>4], hexadecimal[current&0x0f]}
					destination, ok = appendBytes(destination, escaped)
					clear(escaped)
				} else {
					destination, ok = appendByte(destination, current)
				}
			}
			if !ok {
				return destination, false
			}
			continue
		}
		runeValue, size := utf8.DecodeRune(value[index:])
		if size == 1 {
			return destination, false
		}
		if runeValue == '\u2028' || runeValue == '\u2029' {
			escaped := []byte(`\u2028`)
			escaped[5] = hexadecimal[byte(runeValue&0x0f)]
			destination, ok = appendBytes(destination, escaped)
			clear(escaped)
		} else {
			destination, ok = appendBytes(destination, value[index:index+size])
		}
		if !ok {
			return destination, false
		}
		index += size
	}
	return appendByte(destination, '"')
}

func appendLiteral(destination []byte, literal string) ([]byte, bool) {
	if len(destination)+len(literal) > credentialPayloadLimit {
		return destination, false
	}
	return append(destination, literal...), true
}

func appendBytes(destination, value []byte) ([]byte, bool) {
	if len(destination)+len(value) > credentialPayloadLimit {
		return destination, false
	}
	return append(destination, value...), true
}

func appendByte(destination []byte, value byte) ([]byte, bool) {
	if len(destination) >= credentialPayloadLimit {
		return destination, false
	}
	return append(destination, value), true
}
