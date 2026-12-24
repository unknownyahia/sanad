package mergerules

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// yamlText writes a value exactly as PyYAML's safe_dump does with sorted keys, block
// style and no line folding. A proposal's commit ID depends on every byte of its file,
// and contracts/tests/test_merge_rules.py defines those bytes that way.
//
// Text that PyYAML would write in double quotes (line breaks, control characters and
// anything outside ASCII) is refused, so that a difference can never go unnoticed.
func yamlText(value any) (string, error) {
	var out strings.Builder
	if err := writeBlock(&out, value, 0); err != nil {
		return "", err
	}
	return out.String(), nil
}

func writeBlock(out *strings.Builder, value any, indent int) error {
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for i, key := range keys {
			if i > 0 {
				out.WriteString(strings.Repeat(" ", indent))
			}
			name, err := yamlString(key)
			if err != nil {
				return err
			}
			if len(name) >= 128 || key == "" {
				return fmt.Errorf("the key %.20q cannot be written on one line", key)
			}
			out.WriteString(name + ":")
			if err := writeAfterKey(out, v[key], indent); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for i, item := range v {
			if i > 0 {
				out.WriteString(strings.Repeat(" ", indent))
			}
			out.WriteString("- ")
			if isEmptyOrScalar(item) {
				if err := writeScalar(out, item); err != nil {
					return err
				}
				out.WriteString("\n")
			} else if err := writeBlock(out, item, indent+2); err != nil {
				return err
			}
		}
		return nil
	}
	if err := writeScalar(out, value); err != nil {
		return err
	}
	out.WriteString("\n")
	return nil
}

func writeAfterKey(out *strings.Builder, value any, indent int) error {
	if isEmptyOrScalar(value) {
		out.WriteString(" ")
		if err := writeScalar(out, value); err != nil {
			return err
		}
		out.WriteString("\n")
		return nil
	}
	if _, isList := value.([]any); !isList {
		indent += 2 // PyYAML does not indent a list below its key
	}
	out.WriteString("\n" + strings.Repeat(" ", indent))
	return writeBlock(out, value, indent)
}

func isEmptyOrScalar(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return true
}

func writeScalar(out *strings.Builder, value any) error {
	switch v := value.(type) {
	case map[string]any:
		out.WriteString("{}")
	case []any:
		out.WriteString("[]")
	case string:
		text, err := yamlString(v)
		if err != nil {
			return err
		}
		out.WriteString(text)
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case int:
		out.WriteString(strconv.Itoa(v))
	case int64:
		out.WriteString(strconv.FormatInt(v, 10))
	case float64: // encoding/json reads every number as float64; the spec holds only whole ones
		if v != float64(int64(v)) {
			return fmt.Errorf("%v is not a whole number", v)
		}
		out.WriteString(strconv.FormatInt(int64(v), 10))
	default:
		return fmt.Errorf("a %T cannot be written", value)
	}
	return nil
}

// Plain text that a YAML 1.1 reader would take for something else than a string.
var notAString = regexp.MustCompile(`^(?:` + strings.Join([]string{
	`yes|Yes|YES|no|No|NO|true|True|TRUE|false|False|FALSE|on|On|ON|off|Off|OFF`,
	`~|null|Null|NULL|<<|=|!|&|\*`,
	`[-+]?0b[0-1_]+|[-+]?0[0-7_]+|[-+]?(?:0|[1-9][0-9_]*)|[-+]?0x[0-9a-fA-F_]+|[-+]?[1-9][0-9_]*(?::[0-5]?[0-9])+`,
	`[-+]?[0-9][0-9_]*\.[0-9_]*(?:[eE][-+][0-9]+)?|\.[0-9][0-9_]*(?:[eE][-+][0-9]+)?`,
	`[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+\.[0-9_]*|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN)`,
	`[0-9]{4}-[0-9]{2}-[0-9]{2}`,
	`[0-9]{4}-[0-9][0-9]?-[0-9][0-9]?(?:[Tt]|[ \t]+)[0-9][0-9]?:[0-9]{2}:[0-9]{2}(?:\.[0-9]*)?(?:[ \t]*(?:Z|[-+][0-9][0-9]?(?::[0-9]{2})?))?`,
}, "|") + `)$`)

func yamlString(text string) (string, error) {
	for i := 0; i < len(text); i++ {
		if text[i] < 0x20 || text[i] > 0x7e {
			return "", fmt.Errorf("%.40q holds a line break, a control character or a letter outside ASCII", text)
		}
	}
	if text != "" && plainAllowed(text) && !notAString.MatchString(text) {
		return text, nil
	}
	return "'" + strings.ReplaceAll(text, "'", "''") + "'", nil
}

// plainAllowed follows analyze_scalar in PyYAML's emitter, for one line of ASCII.
func plainAllowed(text string) bool {
	last := len(text) - 1
	if text[0] == ' ' || text[last] == ' ' || strings.HasPrefix(text, "---") || strings.HasPrefix(text, "...") {
		return false
	}
	if strings.IndexByte("#,[]{}&*!|>'\"%@`", text[0]) >= 0 {
		return false
	}
	if strings.IndexByte("?:-", text[0]) >= 0 && (last == 0 || text[1] == ' ') {
		return false
	}
	for i := 1; i <= last; i++ {
		if text[i] == ':' && (i == last || text[i+1] == ' ') || text[i] == '#' && text[i-1] == ' ' {
			return false
		}
	}
	return true
}
