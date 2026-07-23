package repo

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

type ignoreMatcher struct {
	rules []ignoreRule
}

type ignoreRule struct {
	negate  bool
	dirOnly bool
	regex   *regexp.Regexp
}

func loadIgnore(root string) (*ignoreMatcher, error) {
	file, err := os.Open(filepath.Join(root, ".mitignore"))
	if errors.Is(err, fs.ErrNotExist) {
		return &ignoreMatcher{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	matcher := &ignoreMatcher{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := ignoreRule{}
		if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		} else if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = line[1:]
		}
		rule.dirOnly = strings.HasSuffix(line, "/")
		line = strings.TrimSuffix(line, "/")
		anchored := strings.HasPrefix(line, "/")
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		expr := globExpression(line)
		if anchored || strings.Contains(line, "/") {
			expr = "^" + expr
		} else {
			expr = `(^|.*/)` + expr
		}
		if rule.dirOnly {
			expr += `(/.*)?$`
		} else {
			expr += "$"
		}
		rule.regex, err = regexp.Compile(expr)
		if err != nil {
			return nil, err
		}
		matcher.rules = append(matcher.rules, rule)
	}
	return matcher, scanner.Err()
}

func (m *ignoreMatcher) Ignored(slashPath string, isDir bool) bool {
	slashPath = strings.TrimPrefix(path.Clean("/"+slashPath), "/")
	ignored := false
	for _, rule := range m.rules {
		if rule.dirOnly && !isDir && !rule.regex.MatchString(slashPath) {
			continue
		}
		if rule.regex.MatchString(slashPath) {
			ignored = !rule.negate
		}
	}
	return ignored
}

func globExpression(pattern string) string {
	var result strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				result.WriteString(".*")
				i++
			} else {
				result.WriteString(`[^/]*`)
			}
		case '?':
			result.WriteString(`[^/]`)
		default:
			result.WriteString(regexp.QuoteMeta(string(pattern[i])))
		}
	}
	return result.String()
}
