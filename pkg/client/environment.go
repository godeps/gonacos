package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const maxEnvironmentBytes = 8 << 20

// ParseEnvironment converts an explicitly selected format to a flat environment.
// JSON requires string values. YAML accepts string, boolean, integer, and float
// scalars and preserves their text; nested values, nulls, aliases, merge keys,
// duplicate keys, and multiple documents are rejected. Dotenv is line-oriented:
// double-quoted values may encode newlines with \n, but physical multiline values are
// rejected. No format performs variable expansion or command evaluation.
//
// Variable names must match [A-Za-z_][A-Za-z0-9_]*. Empty string values are
// allowed; NUL bytes are not. Errors contain positions and reasons, never values.
func ParseEnvironment(content, format string) (map[string]string, error) {
	if len(content) > maxEnvironmentBytes {
		return nil, errors.New("gonacos client: environment configuration exceeds size limit")
	}
	if !utf8.ValidString(content) || strings.ContainsRune(content, '\x00') {
		return nil, errors.New("gonacos client: environment configuration contains invalid text")
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		return parseJSONEnvironment(content)
	case "yaml", "yml":
		return parseYAMLEnvironment(content)
	case "dotenv", "env":
		return parseDotenvEnvironment(content)
	default:
		return nil, errors.New("gonacos client: environment format must be json, yaml, or dotenv")
	}
}

func parseJSONEnvironment(content string) (map[string]string, error) {
	decoder := json.NewDecoder(strings.NewReader(content))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, errors.New("gonacos client: JSON environment must be an object")
	}
	values := make(map[string]string)
	for i := 1; decoder.More(); i++ {
		token, err := decoder.Token()
		if err != nil {
			return nil, environmentError("JSON", i, "invalid object key")
		}
		key, ok := token.(string)
		if !ok || !validEnvironmentName(key) {
			return nil, environmentError("JSON", i, "invalid variable name")
		}
		if _, exists := values[key]; exists {
			return nil, environmentError("JSON", i, "duplicate variable name")
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, environmentError("JSON", i, "invalid value")
		}
		// Unmarshaling null into a string succeeds with an empty value, so
		// require a string token explicitly before decoding it.
		if len(raw) == 0 || raw[0] != '"' {
			return nil, environmentError("JSON", i, "values must be strings")
		}
		var value string
		if json.Unmarshal(raw, &value) != nil || strings.ContainsRune(value, '\x00') {
			return nil, environmentError("JSON", i, "invalid string value")
		}
		values[key] = value
	}
	if closing, err := decoder.Token(); err != nil || closing != json.Delim('}') {
		return nil, errors.New("gonacos client: invalid JSON environment object")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("gonacos client: JSON environment has trailing data")
	}
	return values, nil
}

func parseYAMLEnvironment(content string) (map[string]string, error) {
	decoder := yaml.NewDecoder(strings.NewReader(content))
	var document yaml.Node
	if decoder.Decode(&document) != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("gonacos client: YAML environment must be a flat mapping")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("gonacos client: YAML environment must contain exactly one document")
	}
	root := document.Content[0]
	values := make(map[string]string, len(root.Content)/2)
	for i := 0; i < len(root.Content); i += 2 {
		keyNode, valueNode := root.Content[i], root.Content[i+1]
		line := keyNode.Line
		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" || !validEnvironmentName(keyNode.Value) {
			return nil, environmentError("YAML", line, "invalid variable name")
		}
		if _, exists := values[keyNode.Value]; exists {
			return nil, environmentError("YAML", line, "duplicate variable name")
		}
		if valueNode.Kind != yaml.ScalarNode {
			return nil, environmentError("YAML", line, "values must be scalars without aliases")
		}
		switch valueNode.Tag {
		case "!!str", "!!bool", "!!int", "!!float":
		default:
			return nil, environmentError("YAML", line, "unsupported scalar type; quote the value to use a string")
		}
		if strings.ContainsRune(valueNode.Value, '\x00') {
			return nil, environmentError("YAML", line, "values must not contain NUL bytes")
		}
		values[keyNode.Value] = valueNode.Value
	}
	return values, nil
}

func parseDotenvEnvironment(content string) (map[string]string, error) {
	values := make(map[string]string)
	for i, line := range strings.Split(content, "\n") {
		lineNumber := i + 1
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}
		key, rawValue, found := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !found || !validEnvironmentName(key) {
			return nil, environmentError("dotenv", lineNumber, "expected a valid NAME=value assignment")
		}
		if _, exists := values[key]; exists {
			return nil, environmentError("dotenv", lineNumber, "duplicate variable name")
		}
		value, err := parseDotenvValue(strings.TrimSpace(rawValue))
		if err != nil {
			return nil, environmentError("dotenv", lineNumber, err.Error())
		}
		values[key] = value
	}
	return values, nil
}

func parseDotenvValue(raw string) (string, error) {
	if raw == "" || strings.HasPrefix(raw, "#") {
		return "", nil
	}
	quote := raw[0]
	if quote != '\'' && quote != '"' {
		// An unquoted # starts a comment only when preceded by whitespace.
		// Hashes in URLs, passwords, and other values remain literal.
		for i := 1; i < len(raw); i++ {
			if raw[i] == '#' && (raw[i-1] == ' ' || raw[i-1] == '\t') {
				raw = raw[:i]
				break
			}
		}
		return strings.TrimSpace(raw), nil
	}
	var value strings.Builder
	for i := 1; i < len(raw); i++ {
		ch := raw[i]
		if ch == quote {
			rest := strings.TrimSpace(raw[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", errors.New("unexpected text after a quoted value")
			}
			return value.String(), nil
		}
		if ch != '\\' || quote == '\'' {
			value.WriteByte(ch)
			continue
		}
		i++
		if i >= len(raw) {
			return "", errors.New("unfinished escape in a quoted value")
		}
		switch raw[i] {
		case 'n':
			value.WriteByte('\n')
		case 'r':
			value.WriteByte('\r')
		case 't':
			value.WriteByte('\t')
		case '\\', '"':
			value.WriteByte(raw[i])
		default:
			return "", errors.New("unsupported escape in a quoted value")
		}
	}
	return "", errors.New("unclosed quote; use escaped newlines instead of physical multiline values")
}

func validEnvironmentName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if ch == '_' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || i > 0 && ch >= '0' && ch <= '9' {
			continue
		}
		return false
	}
	return true
}

func environmentError(format string, position int, reason string) error {
	return fmt.Errorf("gonacos client: %s environment entry at %d: %s", format, position, reason)
}

// MergeEnvironment returns a new environment without changing os.Environ or
// either input. Remote values replace inherited ones unless preferLocal is true.
// An inherited empty value still counts as present. Existing duplicate names
// use their last value, matching os/exec; appended names are sorted. Windows
// variable names are compared case-insensitively, as required by that platform.
func MergeEnvironment(base []string, values map[string]string, preferLocal bool) ([]string, error) {
	canonical := func(name string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(name)
		}
		return name
	}
	names := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for name, value := range values {
		if !validEnvironmentName(name) || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return nil, errors.New("gonacos client: invalid environment variable name or value")
		}
		key := canonical(name)
		if _, exists := seen[key]; exists {
			return nil, errors.New("gonacos client: environment variable names collide on this platform")
		}
		seen[key] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]string, 0, len(base)+len(values))
	positions := make(map[string]int, len(base)+len(values))
	for i, entry := range base {
		if strings.ContainsRune(entry, '\x00') {
			return nil, environmentError("inherited", i+1, "NUL bytes are not allowed")
		}
		name, _, found := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" && strings.HasPrefix(entry, "=") {
			// Windows may include per-drive working directories such as
			// =C:=C:\\work; preserve these system entries unchanged.
			result = append(result, entry)
			continue
		}
		if !found || name == "" {
			return nil, environmentError("inherited", i+1, "expected a NAME=value entry")
		}
		key := canonical(name)
		if pos, exists := positions[key]; exists {
			result[pos] = entry
		} else {
			positions[key] = len(result)
			result = append(result, entry)
		}
	}
	for _, name := range names {
		key := canonical(name)
		if pos, exists := positions[key]; exists {
			if !preferLocal {
				result[pos] = name + "=" + values[name]
			}
		} else {
			positions[key] = len(result)
			result = append(result, name+"="+values[name])
		}
	}
	return result, nil
}
