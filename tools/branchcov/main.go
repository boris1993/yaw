//go:build ignore

// Command branchcov checks branch coverage for cmd/yaw without changing the checkout.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	appDir         = "cmd/yaw"
	minimumPercent = 80
)

func main() {
	if err := checkCoverage(); err != nil {
		fmt.Fprintln(os.Stderr, "branchcov:", err)
		os.Exit(1)
	}
}

func checkCoverage() error {
	temp, err := os.MkdirTemp("", "yaw-branchcov-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)

	// Copy the working files so local edits and untracked tests are included.
	for _, name := range []string{"go.mod", "go.sum"} {
		contents, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(temp, name), contents, 0600); err != nil {
			return err
		}
	}
	dir := filepath.Join(temp, appDir)
	if err := os.CopyFS(dir, os.DirFS(appDir)); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return err
	}
	var outcomes []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		if err := instrumentFile(file, &outcomes); err != nil {
			return err
		}
	}
	if len(outcomes) == 0 {
		return fmt.Errorf("no branch outcomes found in %s", appDir)
	}
	if err := writeReporter(dir, outcomes); err != nil {
		return err
	}

	test := exec.Command("go", "test", "-count=1", "-v", "./"+appDir)
	test.Dir = temp
	// Docker integration has its own CI step. Keep local measurement independent of Docker.
	test.Env = append(os.Environ(), "GOWORK=off", "YAW_DOCKER_TEST_CONTEXT=")
	test.Stdout, test.Stderr = os.Stdout, os.Stderr
	return test.Run()
}

func instrumentFile(file string, outcomes *[]string) error {
	src, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	displayName := filepath.Join(appDir, filepath.Base(file))
	tree, err := parser.ParseFile(fset, displayName, src, 0)
	if err != nil {
		return err
	}

	// Insert probes using original offsets, keeping the surrounding Go code intact.
	insertions := make(map[int]string)
	insert := func(pos token.Pos, code string) {
		insertions[fset.Position(pos).Offset] += code
	}
	record := func(pos token.Pos, description string) int {
		id := len(*outcomes)
		*outcomes = append(*outcomes, fmt.Sprintf("%s: %s", fset.Position(pos), description))
		return id
	}
	hit := func(pos token.Pos, description string) {
		id := record(pos, description)
		insert(pos, fmt.Sprintf(";yawBranchHits[%d].Add(1);", id))
	}
	condition := func(expr ast.Expr, statement string) {
		id := record(expr.Pos(), statement+" true")
		record(expr.Pos(), statement+" false")
		insert(expr.Pos(), fmt.Sprintf("yawBranchCondition(%d, ", id))
		insert(expr.End(), ")")
	}
	switchCases := func(body *ast.BlockStmt) {
		hasDefault := false
		for _, stmt := range body.List {
			clause := stmt.(*ast.CaseClause)
			hit(clause.Colon+1, "switch clause")
			hasDefault = hasDefault || clause.List == nil
		}
		if !hasDefault {
			id := record(body.Rbrace, "switch no match")
			insert(body.Rbrace, fmt.Sprintf("\ndefault: yawBranchHits[%d].Add(1)\n", id))
		}
	}

	ast.Inspect(tree, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.IfStmt:
			condition(stmt.Cond, "if")
		case *ast.ForStmt:
			if stmt.Cond != nil {
				condition(stmt.Cond, "for")
			}
		case *ast.RangeStmt:
			hit(stmt.Body.Lbrace+1, "range iteration")
			hit(stmt.End(), "range continuation")
		case *ast.SwitchStmt:
			switchCases(stmt.Body)
		case *ast.TypeSwitchStmt:
			switchCases(stmt.Body)
		case *ast.SelectStmt:
			for _, clause := range stmt.Body.List {
				hit(clause.(*ast.CommClause).Colon+1, "select clause")
			}
		}
		return true
	})

	offsets := make([]int, 0, len(insertions))
	for offset := range insertions {
		offsets = append(offsets, offset)
	}
	slices.Sort(offsets)
	var result strings.Builder
	cursor := 0
	for _, offset := range offsets {
		result.Write(src[cursor:offset])
		result.WriteString(insertions[offset])
		cursor = offset
	}
	result.Write(src[cursor:])
	return os.WriteFile(file, []byte(result.String()), 0600)
}

func writeReporter(dir string, outcomes []string) error {
	const reporter = `package main

import (
	"fmt"
	"os"
	"sync/atomic"
	"testing"
)

var yawBranchHits [%d]atomic.Uint64

func yawBranchCondition(id int, result bool) bool {
	if !result {
		id++
	}
	yawBranchHits[id].Add(1)
	return result
}

func TestMain(m *testing.M) {
	status := m.Run()
	outcomes := %#v
	var missed []string
	for id, outcome := range outcomes {
		if yawBranchHits[id].Load() == 0 {
			missed = append(missed, outcome)
		}
	}
	total := len(outcomes)
	covered := total - len(missed)
	const minimum = %d
	fmt.Printf("Branch coverage: %%d/%%d (%%.2f%%%%), minimum %%d%%%%\n", covered, total, float64(covered)*100/float64(total), minimum)
	if covered*100 < total*minimum {
		fmt.Fprintln(os.Stderr, "Branch coverage below minimum. Uncovered outcomes:")
		for _, outcome := range missed {
			fmt.Fprintln(os.Stderr, "  "+outcome)
		}
		status = 1
	}
	os.Exit(status)
}
`
	return os.WriteFile(filepath.Join(dir, "yaw_branchcov_test.go"),
		fmt.Appendf(nil, reporter, len(outcomes), outcomes, minimumPercent), 0600)
}
