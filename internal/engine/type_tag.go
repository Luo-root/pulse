package engine

import (
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/Luo-root/pulse/fault"
)

const (
	originalPath = "github.com/Luo-root/pulse"
	flowPath     = originalPath + "/core/flow"
	faultPath    = originalPath + "/core/errors"
)

var (
	enginePackage = reflect.TypeFor[Site]().PkgPath()
	faultPackage  = reflect.TypeFor[fault.SkipError]().PkgPath()
	typeTokens    = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|\.\.\.|[^][ ,()*{};\t"]+`)
)

// keyTypeTag 复用 Go 的类型拼写。具名类型按定义包判断，泛型实参由
// Go 写成完整路径。旧图使用移包前的根路径，当前图沿用已经落盘的分包路径。
func keyTypeTag(typ reflect.Type, original bool) string {
	if typ == nil {
		return ""
	}
	text := typ.String()
	if !strings.Contains(text, ".") || (!strings.Contains(text, "engine.") && !strings.Contains(text, "fault.") &&
		!strings.Contains(text, enginePackage+".") && !strings.Contains(text, faultPackage+".")) {
		return text
	}
	if typ.Name() != "" {
		switch typ.PkgPath() {
		case enginePackage:
			text = "pulse." + typ.Name()
		case faultPackage:
			if original {
				return "pulse." + typ.Name()
			}
			return "errors." + typ.Name()
		}
		return typeArguments(text, original)
	}
	return compositeTypeTag(typ, text, original)
}

// 仅复合类型需要递归处理。按反射顺序替换类型位置，保留业务字段、同名外部包及结构体标签。
func compositeTypeTag(typ reflect.Type, text string, original bool) string {
	var out strings.Builder
	appendType := func(child reflect.Type) {
		before, after, found := strings.Cut(text, child.String())
		if found {
			out.WriteString(before)
			out.WriteString(keyTypeTag(child, original))
			text = after
		}
	}
	switch typ.Kind() {
	case reflect.Map:
		appendType(typ.Key())
		appendType(typ.Elem())
	case reflect.Pointer, reflect.Array, reflect.Slice, reflect.Chan:
		appendType(typ.Elem())
	case reflect.Struct:
		for field := range typ.Fields() {
			appendType(field.Type)
			if field.Tag != "" {
				tag := strconv.Quote(string(field.Tag))
				before, after, found := strings.Cut(text, tag)
				if found {
					out.WriteString(before)
					out.WriteString(tag)
					text = after
				}
			}
		}
	case reflect.Func:
		for index := range typ.NumIn() {
			param := typ.In(index)
			if typ.IsVariadic() && index == typ.NumIn()-1 {
				param = param.Elem()
			}
			appendType(param)
		}
		for result := range typ.Outs() {
			appendType(result)
		}
	case reflect.Interface:
		for method := range typ.Methods() {
			signature := strings.TrimPrefix(method.Type.String(), "func")
			before, after, found := strings.Cut(text, signature)
			if found {
				out.WriteString(before)
				out.WriteString(strings.TrimPrefix(keyTypeTag(method.Type, original), "func"))
				text = after
			}
		}
	}
	if out.Len() == 0 {
		return text
	}
	return out.String() + text
}

func typeArguments(text string, original bool) string {
	if !strings.Contains(text, "[") || !strings.Contains(text, "/") {
		return text
	}
	workflow, errors := flowPath, faultPath
	if original {
		workflow, errors = originalPath, originalPath
	}
	return typeTokens.ReplaceAllStringFunc(text, func(token string) string {
		if name, ok := strings.CutPrefix(token, enginePackage+"."); ok && !strings.ContainsAny(name, "./") {
			return workflow + "." + name
		}
		if name, ok := strings.CutPrefix(token, faultPackage+"."); ok && !strings.ContainsAny(name, "./") {
			return errors + "." + name
		}
		return token
	})
}
