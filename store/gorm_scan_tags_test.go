package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// TestGormScanDestinationStructsHaveExplicitColumnTags enforces §7.5 Invariant #1
// ("The flow_ok Alias Bug Lesson"):
// Every Go struct passed to GORM .Scan(&dest) across non-test files in package
// store MUST carry an explicit `gorm:"column:<exact_alias>"` tag on 100% of its
// fields so GORM's default snake_case digit-stripping (`NetFlowBuckets4h` ->
// `net_flow_buckets4h`) can never silently leave telemetry counters at 0.
func TestGormScanDestinationStructsHaveExplicitColumnTags(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read store dir: %v", err)
	}

	var files []*ast.File
	fileNames := make(map[*ast.File]string)
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		af, pErr := parser.ParseFile(fset, name, nil, 0)
		if pErr != nil {
			t.Fatalf("parse %s: %v", name, pErr)
		}
		files = append(files, af)
		fileNames[af] = name
	}

	// Collect package-level struct declarations.
	pkgStructs := make(map[string]*ast.StructType)
	for _, af := range files {
		for _, decl := range af.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				if st, ok := ts.Type.(*ast.StructType); ok {
					pkgStructs[ts.Name.Name] = st
				}
			}
		}
	}

	checkedScans := 0
	for _, af := range files {
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			violations, count := auditFuncScanCalls(fset, fn.Body, pkgStructs)
			checkedScans += count
			for _, v := range violations {
				t.Errorf("%s: %s", filepath.Base(fileNames[af]), v)
			}
		}
	}

	if checkedScans == 0 {
		t.Fatalf("expected to inspect >= 1 struct .Scan() call in store/, got 0")
	}
}

// TestGormScanTagAuditorCatchesUntaggedDigitField verifies that the AST auditor
// itself catches the exact `NetFlowBuckets4h` untagged class of bug.
func TestGormScanTagAuditorCatchesUntaggedDigitField(t *testing.T) {
	const badSrc = `package store
func sample() {
	type brokenAgg struct {
		Symbol           string ` + "`gorm:\"column:symbol\"`" + `
		NetFlowBuckets4h int
	}
	var rows []brokenAgg
	db.Raw("SELECT symbol, COUNT(*) AS net_flow_buckets_4h").Scan(&rows)
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "broken.go", badSrc, 0)
	if err != nil {
		t.Fatalf("parse sample: %v", err)
	}
	fn := af.Decls[0].(*ast.FuncDecl)
	violations, count := auditFuncScanCalls(fset, fn.Body, map[string]*ast.StructType{})
	if count != 1 || len(violations) != 1 || !strings.Contains(violations[0], "NetFlowBuckets4h") {
		t.Fatalf("expected auditor to catch untagged NetFlowBuckets4h, got count=%d violations=%v", count, violations)
	}
}

func auditFuncScanCalls(fset *token.FileSet, body *ast.BlockStmt, pkgStructs map[string]*ast.StructType) (violations []string, structScans int) {
	localStructs := make(map[string]*ast.StructType)
	varTypes := make(map[string]ast.Expr)

	// Pass 1: collect function-local type definitions and variable declarations.
	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.TypeSpec:
			if st, ok := stmt.Type.(*ast.StructType); ok {
				localStructs[stmt.Name.Name] = st
			}
		case *ast.ValueSpec:
			if stmt.Type != nil {
				for _, name := range stmt.Names {
					varTypes[name.Name] = stmt.Type
				}
			}
		}
		return true
	})

	resolveStruct := func(expr ast.Expr) (string, *ast.StructType) {
		baseName := baseTypeName(expr)
		if baseName == "" || isBuiltinScalarType(baseName) {
			return "", nil
		}
		if st, ok := localStructs[baseName]; ok {
			return baseName, st
		}
		if st, ok := pkgStructs[baseName]; ok {
			return baseName, st
		}
		return "", nil
	}

	// Pass 2: inspect .Scan(&ident) calls (excluding database/sql Row.Scan with >1 args).
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Scan" {
			return true
		}
		unary, ok := call.Args[0].(*ast.UnaryExpr)
		if !ok || unary.Op != token.AND {
			return true
		}
		ident, ok := unary.X.(*ast.Ident)
		if !ok {
			return true
		}
		vType, hasVar := varTypes[ident.Name]
		if !hasVar {
			return true
		}
		typeName, st := resolveStruct(vType)
		if st == nil {
			return true
		}
		structScans++
		pos := fset.Position(call.Pos())
		for _, field := range st.Fields.List {
			if len(field.Names) == 0 {
				continue
			}
			hasColTag := false
			if field.Tag != nil {
				rawTag, uErr := strconv.Unquote(field.Tag.Value)
				if uErr != nil {
					rawTag = strings.Trim(field.Tag.Value, "`")
				}
				gormVal := reflect.StructTag(rawTag).Get("gorm")
				for _, part := range strings.Split(gormVal, ";") {
					part = strings.TrimSpace(part)
					if strings.HasPrefix(part, "column:") && len(strings.TrimPrefix(part, "column:")) > 0 {
						hasColTag = true
						break
					}
				}
			}
			if !hasColTag {
				for _, fn := range field.Names {
					violations = append(violations, fmt.Sprintf(
						"line %d: .Scan(&%s) target struct %s.%s lacks explicit `gorm:\"column:...\"` tag",
						pos.Line, ident.Name, typeName, fn.Name))
				}
			}
		}
		return true
	})

	return violations, structScans
}

func baseTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return baseTypeName(t.X)
	case *ast.ArrayType:
		return baseTypeName(t.Elt)
	case *ast.SelectorExpr:
		return t.Sel.Name
	default:
		return ""
	}
}

func isBuiltinScalarType(name string) bool {
	switch name {
	case "string", "bool", "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "float32", "float64", "byte":
		return true
	default:
		return false
	}
}
