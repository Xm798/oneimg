package images

import (
	"errors"
	"strings"
	"unicode"
)

// ErrTemplateInvalid is wrapped by errors whose message states the reason for the user.
var ErrTemplateInvalid = errors.New("invalid name template")

// templateVariables must match ReplaceMagicVariables. moon is the old spelling of month.
var templateVariables = map[string]bool{
	"year": true, "month": true, "moon": true, "day": true, "hour": true, "minute": true, "second": true,
	"role": true, "random": true, "uuid": true, "filename": true,
}

func templateError(message string) error {
	return &templateValidationError{message: message}
}

type templateValidationError struct{ message string }

func (e *templateValidationError) Error() string { return e.message }
func (e *templateValidationError) Unwrap() error { return ErrTemplateInvalid }

// checkTemplateVariables requires paired braces and known variables, matching case.
func checkTemplateVariables(value string) error {
	rest := value
	for {
		open := strings.IndexAny(rest, "{}")
		if open < 0 {
			return nil
		}
		if rest[open] == '}' {
			return templateError("花括号没有成对")
		}
		end := strings.IndexAny(rest[open+1:], "{}")
		if end < 0 || rest[open+1+end] == '{' {
			return templateError("花括号没有成对")
		}
		name := rest[open+1 : open+1+end]
		if !templateVariables[name] {
			return templateError("不支持的变量 {" + name + "}")
		}
		rest = rest[open+1+end+1:]
	}
}

func hasControlRune(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

// ValidatePathTemplate accepts an empty value, which selects the default path.
func ValidatePathTemplate(value string) error {
	if value == "" {
		return nil
	}
	if hasControlRune(value) {
		return templateError("存储路径不能包含控制字符")
	}
	if strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return templateError("存储路径不能包含空格")
	}
	if strings.Contains(value, `\`) {
		return templateError(`存储路径的目录之间要用 /，不能用 \`)
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "." || segment == ".." {
			return templateError("存储路径不能包含 . 或 .. 目录")
		}
	}
	return checkTemplateVariables(value)
}

// ValidateNameTemplate accepts / and other special characters because SafeName
// replaces them in the generated name.
func ValidateNameTemplate(value string) error {
	if value == "" {
		return nil
	}
	if hasControlRune(value) {
		return templateError("文件名模板不能包含控制字符")
	}
	return checkTemplateVariables(value)
}
