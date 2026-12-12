package main

import (
	"fmt"
	"strings"
	"unicode"
)

func skillArguments(value any, windows bool) ([]string, error) {
	switch value := value.(type) {
	case nil:
		return nil, nil
	case []string:
		return append([]string(nil), value...), nil
	case []any:
		args := make([]string, len(value))
		for i, item := range value {
			arg, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("args[%d] must be a string", i)
			}
			args[i] = arg
		}
		return args, nil
	case string:
		if windows {
			return splitWindowsArgs(value)
		}
		return splitPOSIXArgs(value)
	default:
		return nil, fmt.Errorf("args must be a string array or a legacy argument string")
	}
}

// Compatibility tokenisation only: no variable/command expansion, pipelines,
// redirection or globbing. Shell metacharacters are ordinary argument bytes.
func splitPOSIXArgs(text string) ([]string, error) {
	var args []string
	var word strings.Builder
	var quote rune
	escaped, started := false, false
	for _, r := range text {
		if escaped {
			if quote == '"' && r != '$' && r != '`' && r != '"' && r != '\\' && r != '\n' {
				word.WriteRune('\\')
			}
			if r != '\n' {
				word.WriteRune(r)
			}
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped, started = true, true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
			continue
		}
		switch {
		case r == '\'' || r == '"':
			quote, started = r, true
		case unicode.IsSpace(r):
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if escaped || quote != 0 {
		return nil, fmt.Errorf("args contains an unfinished escape or quote; use an argument array")
	}
	if started {
		args = append(args, word.String())
	}
	return args, nil
}

// Windows command-line quoting: backslashes are literal except immediately
// before a double quote. Single quotes have no special meaning on Windows.
func splitWindowsArgs(text string) ([]string, error) {
	var args []string
	for i := 0; i < len(text); {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i == len(text) {
			break
		}
		var word strings.Builder
		quoted := false
		for i < len(text) {
			if !quoted && (text[i] == ' ' || text[i] == '\t') {
				break
			}
			slashes := 0
			for i < len(text) && text[i] == '\\' {
				slashes++
				i++
			}
			if i < len(text) && text[i] == '"' {
				word.WriteString(strings.Repeat("\\", slashes/2))
				if slashes%2 != 0 {
					word.WriteByte('"')
				} else if quoted && i+1 < len(text) && text[i+1] == '"' {
					word.WriteByte('"')
					i++
				} else {
					quoted = !quoted
				}
				i++
				continue
			}
			word.WriteString(strings.Repeat("\\", slashes))
			if i < len(text) && !quoted && (text[i] == ' ' || text[i] == '\t') {
				break
			}
			if i < len(text) {
				word.WriteByte(text[i])
				i++
			}
		}
		if quoted {
			return nil, fmt.Errorf("args contains an unfinished quote; use an argument array")
		}
		args = append(args, word.String())
	}
	return args, nil
}
