//go:build ignore

// 用编译器导出数据核对公开包的 API 与独立清单。
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const (
	module = "github.com/Luo-root/pulse"
	golden = "testdata/api.golden"
)

func main() {
	update := flag.Bool("update", false, "根据已审定的 API 更新清单")
	flag.Parse()
	packages := load()
	root, flow := packages[module], packages[module+"/flow"]
	constructors := []string{"New", "NewKey", "NewNode", "NewPort", "NewRegistry"}
	if !slices.Equal(exports(root), constructors) {
		log.Fatalf("根包只应导出五个构造器，实际为 %v", exports(root))
	}
	for _, name := range constructors {
		if _, ok := root.Scope().Lookup(name).(*types.Func); !ok {
			log.Fatalf("pulse.%s 应声明为函数", name)
		}
	}
	for _, name := range exports(flow) {
		if strings.HasPrefix(name, "New") {
			log.Fatalf("构造器 %s 应由根包提供", name)
		}
	}

	var current bytes.Buffer
	for _, path := range slices.Sorted(maps.Keys(packages)) {
		pkg := packages[path]
		fmt.Fprintf(&current, "package %s // %s\n\n", pkg.Name(), pkg.Path())
		for _, name := range exports(pkg) {
			describe(&current, pkg.Scope().Lookup(name))
		}
		fmt.Fprintln(&current)
	}
	data := append(bytes.TrimSpace(current.Bytes()), '\n')
	if *update {
		if err := os.WriteFile(golden, data, 0644); err != nil {
			log.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		log.Fatal(err)
	}
	if !bytes.Equal(want, data) {
		index := 0
		for index < min(len(want), len(data)) && want[index] == data[index] {
			index++
		}
		line := 1 + bytes.Count(want[:index], []byte("\n"))
		log.Fatalf("公开声明与 %s:%d 不一致。确认变更后运行 go run ./scripts/checkapi.go -update 并复核差异", golden, line)
	}
}

func load() map[string]*types.Package {
	cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "-export", "-json=ImportPath,Export,DepOnly", "./...")
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		log.Fatal(err)
	}
	archives := make(map[string]string)
	var public []string
	decoder := json.NewDecoder(bytes.NewReader(output))
	for decoder.More() {
		var pkg struct {
			ImportPath, Export string
			DepOnly            bool
		}
		if err := decoder.Decode(&pkg); err != nil {
			log.Fatal(err)
		}
		archives[pkg.ImportPath] = pkg.Export
		if !pkg.DepOnly && pkg.Export != "" && !strings.Contains(pkg.ImportPath+"/", "/internal/") {
			public = append(public, pkg.ImportPath)
		}
	}
	reader := importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(archives[path])
	})
	packages := make(map[string]*types.Package)
	for _, path := range public {
		pkg, err := reader.Import(path)
		if err != nil {
			log.Fatal(err)
		}
		packages[pkg.Path()] = pkg
	}
	for _, dir := range []string{"", "/flow", "/fault", "/observe", "/yaml"} {
		if packages[module+dir] == nil {
			log.Fatalf("缺少公开包 %s%s", module, dir)
		}
	}
	return packages
}

func exports(pkg *types.Package) []string {
	return slices.DeleteFunc(pkg.Scope().Names(), func(name string) bool { return !token.IsExported(name) })
}

func describe(out *bytes.Buffer, obj types.Object) {
	qualify := func(pkg *types.Package) string {
		if pkg == obj.Pkg() {
			return ""
		}
		if pkg.Path() == module+"/internal/engine" || pkg.Path() == module+"/flow" {
			return pkg.Name()
		}
		return pkg.Path()
	}
	switch item := obj.(type) {
	case *types.Const:
		fmt.Fprintf(out, "%s = %s\n", types.ObjectString(item, qualify), item.Val().ExactString())
	case *types.TypeName:
		if item.IsAlias() {
			fmt.Fprint(out, types.ObjectString(item, qualify))
		} else {
			fmt.Fprintf(out, "type %s", types.TypeString(item.Type(), qualify))
		}
		describeType(out, item)
	default:
		fmt.Fprintln(out, types.ObjectString(item, qualify))
	}
}

func describeType(out *bytes.Buffer, item *types.TypeName) {
	typ := item.Type()
	owner := item.Pkg()
	if named, ok := types.Unalias(typ).(*types.Named); ok {
		owner = named.Obj().Pkg()
	}
	qualify := types.RelativeTo(owner)
	if record, ok := typ.Underlying().(*types.Struct); ok {
		fmt.Fprintf(out, " struct (comparable=%t)\n", types.Comparable(typ))
		for index := range record.NumFields() {
			field := record.Field(index)
			if !field.Exported() {
				continue
			}
			fmt.Fprintf(out, "    %s", types.ObjectString(field, qualify))
			if tag := record.Tag(index); tag != "" {
				fmt.Fprintf(out, " `%s`", tag)
			}
			fmt.Fprintln(out)
		}
	} else {
		fmt.Fprintln(out, "", types.TypeString(typ.Underlying(), qualify))
	}
	if _, ok := typ.Underlying().(*types.Interface); ok {
		return
	}
	values := types.NewMethodSet(typ)
	pointers := types.NewMethodSet(types.NewPointer(typ))
	for index := range pointers.Len() {
		method := pointers.At(index)
		if !method.Obj().Exported() {
			continue
		}
		receiver := item.Name()
		if alias, ok := typ.(*types.Alias); ok && alias.TypeParams().Len() > 0 {
			var args []string
			for param := range alias.TypeParams().Len() {
				args = append(args, alias.TypeParams().At(param).Obj().Name())
			}
			receiver += "[" + strings.Join(args, ", ") + "]"
		}
		if values.Lookup(nil, method.Obj().Name()) == nil {
			receiver = "*" + receiver
		}
		fmt.Fprintf(out, "    func (%s) %s%s\n", receiver, method.Obj().Name(), strings.TrimPrefix(types.TypeString(method.Type(), qualify), "func"))
	}
}
