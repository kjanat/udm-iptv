package config

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type v4EnvironmentFileParserState int

const (
	v4EnvironmentFileBeforeKey v4EnvironmentFileParserState = iota
	v4EnvironmentFileKey
	v4EnvironmentFileBeforeValue
	v4EnvironmentFileUnquotedValue
	v4EnvironmentFileUnquotedValueEscape
	v4EnvironmentFileSingleQuotedValue
	v4EnvironmentFileDoubleQuotedValue
	v4EnvironmentFileDoubleQuotedValueEscape
	v4EnvironmentFileComment
	v4EnvironmentFileCommentEscape
)

const (
	v4EnvironmentFileWhitespace           = " \t\n\r"
	v4EnvironmentFileNewline              = "\n\r"
	v4EnvironmentFileCommentStart         = "#\x3b"
	v4EnvironmentFileDoubleQuoteEscapable = "\"\\`$"
	v4EnvironmentFileNoTrailingWhitespace = -1

	v4EnvironmentFileASCIIDelete              = 0x7f
	v4EnvironmentFileNoncharacterBlockFirst   = 0xfdd0
	v4EnvironmentFileNoncharacterBlockLast    = 0xfdef
	v4EnvironmentFileNoncharacterPlaneEndMask = 0xfffe
)

var v4EnvironmentFileParserSteps = [...]func(*v4EnvironmentFileParser, byte){
	v4EnvironmentFileBeforeKey:               (*v4EnvironmentFileParser).beforeKey,
	v4EnvironmentFileKey:                     (*v4EnvironmentFileParser).insideKey,
	v4EnvironmentFileBeforeValue:             (*v4EnvironmentFileParser).beforeValue,
	v4EnvironmentFileUnquotedValue:           (*v4EnvironmentFileParser).insideUnquotedValue,
	v4EnvironmentFileUnquotedValueEscape:     (*v4EnvironmentFileParser).afterUnquotedBackslash,
	v4EnvironmentFileSingleQuotedValue:       (*v4EnvironmentFileParser).insideSingleQuotes,
	v4EnvironmentFileDoubleQuotedValue:       (*v4EnvironmentFileParser).insideDoubleQuotes,
	v4EnvironmentFileDoubleQuotedValueEscape: (*v4EnvironmentFileParser).afterDoubleQuotedBackslash,
	v4EnvironmentFileComment:                 (*v4EnvironmentFileParser).insideComment,
	v4EnvironmentFileCommentEscape:           (*v4EnvironmentFileParser).afterCommentBackslash,
}

type v4EnvironmentFileParser struct {
	state                        v4EnvironmentFileParserState
	key                          []byte
	value                        []byte
	keyTrailingWhitespaceStart   int
	valueTrailingWhitespaceStart int
	assignments                  map[string]string
	err                          error
}

// The v4 service unit loaded /etc/udm-iptv.conf through EnvironmentFile= of systemd v247, the version UniFi OS ships.
func parseLegacyAssignments(text string) (map[string]string, error) {
	text, _, _ = strings.Cut(text, "\x00")
	parser := v4EnvironmentFileParser{assignments: map[string]string{}}
	for index := 0; index < len(text) && parser.err == nil; index++ {
		v4EnvironmentFileParserSteps[parser.state](&parser, text[index])
	}
	parser.finishAtEndOfFile()
	if parser.err != nil {
		return nil, parser.err
	}

	return importableV4EnvironmentFileAssignments(parser.assignments), nil
}

func (parser *v4EnvironmentFileParser) finishAtEndOfFile() {
	if parser.err == nil && parser.state >= v4EnvironmentFileBeforeValue && parser.state <= v4EnvironmentFileDoubleQuotedValueEscape {
		parser.pushAssignment(parser.state == v4EnvironmentFileUnquotedValue)
	}
}

func importableV4EnvironmentFileAssignments(assignments map[string]string) map[string]string {
	values := map[string]string{}
	for key, value := range assignments {
		if legacyKey(key) && v4EnvironmentFileNameIsValid(key) && v4EnvironmentFileValueIsValid(value) {
			values[key] = value
		}
	}

	return values
}

func legacyKey(key string) bool {
	return strings.HasPrefix(key, "IPTV_") || key == "NO_GATEWAY"
}

func v4EnvironmentFileByteIn(set string, char byte) bool {
	return strings.IndexByte(set, char) >= 0
}

func (parser *v4EnvironmentFileParser) beforeKey(char byte) {
	switch {
	case v4EnvironmentFileByteIn(v4EnvironmentFileCommentStart, char):
		parser.state = v4EnvironmentFileComment
	case !v4EnvironmentFileByteIn(v4EnvironmentFileWhitespace, char):
		parser.state = v4EnvironmentFileKey
		parser.keyTrailingWhitespaceStart = v4EnvironmentFileNoTrailingWhitespace
		parser.key = append(parser.key, char)
	}
}

func (parser *v4EnvironmentFileParser) insideKey(char byte) {
	switch {
	case v4EnvironmentFileByteIn(v4EnvironmentFileNewline, char):
		parser.state = v4EnvironmentFileBeforeKey
		parser.key = parser.key[:0]
	case char == '=':
		parser.state = v4EnvironmentFileBeforeValue
		parser.valueTrailingWhitespaceStart = v4EnvironmentFileNoTrailingWhitespace
	default:
		parser.keyTrailingWhitespaceStart = trackTrailingWhitespace(parser.keyTrailingWhitespaceStart, len(parser.key), char)
		parser.key = append(parser.key, char)
	}
}

func (parser *v4EnvironmentFileParser) beforeValue(char byte) {
	switch {
	case v4EnvironmentFileByteIn(v4EnvironmentFileNewline, char):
		parser.state = v4EnvironmentFileBeforeKey
		parser.pushAssignment(false)
	case char == '\'':
		parser.state = v4EnvironmentFileSingleQuotedValue
	case char == '"':
		parser.state = v4EnvironmentFileDoubleQuotedValue
	case char == '\\':
		parser.state = v4EnvironmentFileUnquotedValueEscape
	case !v4EnvironmentFileByteIn(v4EnvironmentFileWhitespace, char):
		parser.state = v4EnvironmentFileUnquotedValue
		parser.value = append(parser.value, char)
	}
}

func (parser *v4EnvironmentFileParser) insideUnquotedValue(char byte) {
	switch {
	case v4EnvironmentFileByteIn(v4EnvironmentFileNewline, char):
		parser.state = v4EnvironmentFileBeforeKey
		parser.pushAssignment(true)
	case char == '\\':
		parser.state = v4EnvironmentFileUnquotedValueEscape
		parser.valueTrailingWhitespaceStart = v4EnvironmentFileNoTrailingWhitespace
	default:
		parser.valueTrailingWhitespaceStart = trackTrailingWhitespace(parser.valueTrailingWhitespaceStart, len(parser.value), char)
		parser.value = append(parser.value, char)
	}
}

func (parser *v4EnvironmentFileParser) afterUnquotedBackslash(char byte) {
	parser.state = v4EnvironmentFileUnquotedValue
	if !v4EnvironmentFileByteIn(v4EnvironmentFileNewline, char) {
		parser.value = append(parser.value, char)
	}
}

func (parser *v4EnvironmentFileParser) insideSingleQuotes(char byte) {
	if char == '\'' {
		parser.state = v4EnvironmentFileBeforeValue

		return
	}
	parser.value = append(parser.value, char)
}

func (parser *v4EnvironmentFileParser) insideDoubleQuotes(char byte) {
	switch char {
	case '"':
		parser.state = v4EnvironmentFileBeforeValue
	case '\\':
		parser.state = v4EnvironmentFileDoubleQuotedValueEscape
	default:
		parser.value = append(parser.value, char)
	}
}

func (parser *v4EnvironmentFileParser) afterDoubleQuotedBackslash(char byte) {
	parser.state = v4EnvironmentFileDoubleQuotedValue
	switch {
	case v4EnvironmentFileByteIn(v4EnvironmentFileDoubleQuoteEscapable, char):
		parser.value = append(parser.value, char)
	case char != '\n':
		parser.value = append(parser.value, '\\', char)
	}
}

func (parser *v4EnvironmentFileParser) insideComment(char byte) {
	switch {
	case char == '\\':
		parser.state = v4EnvironmentFileCommentEscape
	case v4EnvironmentFileByteIn(v4EnvironmentFileNewline, char):
		parser.state = v4EnvironmentFileBeforeKey
	}
}

func (parser *v4EnvironmentFileParser) afterCommentBackslash(byte) {
	parser.state = v4EnvironmentFileComment
}

func trackTrailingWhitespace(start, length int, char byte) int {
	switch {
	case !v4EnvironmentFileByteIn(v4EnvironmentFileWhitespace, char):
		return v4EnvironmentFileNoTrailingWhitespace
	case start == v4EnvironmentFileNoTrailingWhitespace:
		return length
	default:
		return start
	}
}

func (parser *v4EnvironmentFileParser) pushAssignment(chompValue bool) {
	if chompValue && parser.valueTrailingWhitespaceStart != v4EnvironmentFileNoTrailingWhitespace {
		parser.value = parser.value[:parser.valueTrailingWhitespaceStart]
	}
	if parser.keyTrailingWhitespaceStart != v4EnvironmentFileNoTrailingWhitespace {
		parser.key = parser.key[:parser.keyTrailingWhitespaceStart]
	}
	key, value := string(parser.key), string(parser.value)
	parser.key, parser.value = parser.key[:0], nil
	switch {
	case !v4EnvironmentFileUTF8IsValid(key):
		parser.err = fmt.Errorf("parse v4 configuration: key %q %w", key, errV4EnvironmentFileHasInvalidUTF8)
	case !v4EnvironmentFileUTF8IsValid(value):
		parser.err = fmt.Errorf("parse v4 configuration: %s=%q %w", key, value, errV4EnvironmentFileHasInvalidUTF8)
	default:
		parser.assignments[key] = value
	}
}

func v4EnvironmentFileUTF8IsValid(text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	for _, char := range text {
		if (char >= v4EnvironmentFileNoncharacterBlockFirst && char <= v4EnvironmentFileNoncharacterBlockLast) ||
			char&v4EnvironmentFileNoncharacterPlaneEndMask == v4EnvironmentFileNoncharacterPlaneEndMask {
			return false
		}
	}

	return true
}

func v4EnvironmentFileNameIsValid(name string) bool {
	for index := range len(name) {
		if !isV4EnvironmentFileNameByte(name[index]) {
			return false
		}
	}

	return true
}

func isV4EnvironmentFileNameByte(char byte) bool {
	return char == '_' || ('A' <= char && char <= 'Z') || ('a' <= char && char <= 'z') || ('0' <= char && char <= '9')
}

func v4EnvironmentFileValueIsValid(value string) bool {
	for index := range len(value) {
		char := value[index]
		if (char < ' ' && char != '\t' && char != '\n') || char == v4EnvironmentFileASCIIDelete {
			return false
		}
	}

	return true
}
