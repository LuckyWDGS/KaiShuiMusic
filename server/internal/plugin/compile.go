package plugin

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
)

// Compiling is native Go code that never observes vm.Interrupt or a context,
// and goja's compiler is quadratic on long operator chains: for every binary
// expression it asks the node for its start position, which walks down the
// left operand to the first token. "1+1+…+1" with 40 000 terms (80 KB) takes
// seconds and a 2 MiB chain takes hours, recursing a million frames deep. The
// source is therefore parsed first (linear) and its compile cost is estimated
// on the AST; sources over the limit are refused before goja.CompileAST runs.
//
// The compiler also recurses once per AST level, and a Go stack overflow is
// fatal to the whole process (recover cannot catch it). goja's parser limits
// the nesting it parses recursively, but builds chains such as "a.b.c",
// "f()()", "a?.b?.c" and tagged templates "g``````" in a loop, so a 2 MiB
// source can be a million levels deep; the AST depth is bounded as well.
//
// A regular expression literal is a single AST node, but CompileAST compiles
// its pattern with regexp2, whose prefix analysis recurses once per group:
// 600 000 nested groups (1.2 MB) overflow the stack the same way. The group
// nesting of every literal is bounded too.

// defaultMaxCompileCost is the default limit for compileCost. One unit is one
// step of such a start-position walk, about 5 ns of compile time on a desktop,
// so the limit costs about 50 ms there and stays well under a second on a slow
// phone. Real code is far below it (Vue's 600 KB development build scores about
// 26 000); a single left-deep chain reaches it at roughly 4 500 terms.
const defaultMaxCompileCost = 10_000_000

// defaultMaxCompileDepth bounds the AST depth, counted in AST nodes. It equals
// the nesting limit of goja's parser; real code stays below about 100 (Vue,
// TypeScript, acorn: 30 to 96), and 10 000 levels of any chain compile within
// 32 MB of stack (Go's limit is 1 GB on 64-bit and 250 MB on 32-bit platforms).
const defaultMaxCompileDepth = 10_000

// maxRegexpNesting bounds the group nesting of a regular expression literal.
// It is the nesting limit of Go's regexp package; real patterns nest under 20.
const maxRegexpNesting = 1000

// maxConcurrentCompiles bounds how many plugin sources compile at once in the
// whole process. A compile that outlives the load that started it (see
// runBounded) keeps its slot until it really ends, so abandoned compiles cannot
// occupy every core; new loads wait for a slot only until their own deadline.
const maxConcurrentCompiles = 2

var compileSlots = make(chan struct{}, maxConcurrentCompiles)

var errTooComplex = errors.New("插件脚本过于复杂（运算表达式链过长），无法加载")

var errTooDeep = errors.New("插件脚本过于复杂（表达式嵌套层数过多），无法加载")

// compileModule parses and compiles a plugin's source wrapped as a CommonJS
// module function. It waits for a compile slot until ctx ends.
func compileModule(ctx context.Context, code string, opts options) (prg *goja.Program, err error) {
	slots := opts.compileSlots
	if slots == nil {
		slots = compileSlots
	}
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slots }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tree, err := goja.Parse("index.js", moduleHead+code+moduleTail)
	if err != nil {
		return nil, fmt.Errorf("插件脚本语法错误：%v", err)
	}
	limit := opts.maxCompileCost
	if limit <= 0 {
		limit = defaultMaxCompileCost
	}
	maxDepth := opts.maxCompileDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxCompileDepth
	}
	cost, tooDeep := compileCost(tree, limit, maxDepth)
	if tooDeep {
		return nil, errTooDeep
	}
	if cost > limit {
		return nil, errTooComplex
	}
	defer func() {
		// CompileAST only recovers its own syntax errors; an engine bug must
		// fail this plugin, not the whole server.
		if r := recover(); r != nil {
			prg, err = nil, fmt.Errorf("插件脚本编译失败：%v", r)
		}
	}()
	prg, err = goja.CompileAST(tree, false)
	if err != nil {
		return nil, fmt.Errorf("插件脚本语法错误：%v", err)
	}
	return prg, nil
}

var astPkgPath = reflect.TypeOf(ast.Program{}).PkgPath()

// startChild names the child whose start position is a node's own start
// position (its Idx0), for the node types where that is a child at all.
// The empty name means index 0 of the Sequence slice.
func startChild(n any) (field string, ok bool) {
	switch n := n.(type) {
	case *ast.BinaryExpression, *ast.AssignExpression, *ast.BracketExpression, *ast.DotExpression, *ast.PrivateDotExpression:
		return "Left", true
	case *ast.CallExpression:
		return "Callee", true
	case *ast.Optional, *ast.OptionalChain:
		// Both embed the expression they wrap, and the compiler asks each of
		// them for its start position: "a?.b?.c" is quadratic like "1+1+1".
		return "Expression", true
	case *ast.ConditionalExpression:
		return "Test", true
	case *ast.SequenceExpression:
		return "", true
	case *ast.UnaryExpression:
		if n.Postfix {
			return "Operand", true
		}
	}
	return "", false
}

// costItem is a value still to visit, the number of chain nodes above it
// whose start-position walk passes through it, and the number of AST nodes
// above it.
type costItem struct {
	v     reflect.Value
	above int
	depth int
}

// compileCost estimates the compiler's start-position work: the sum, over
// every expression whose start position is one of its children's, of the
// length of that walk. Each node adds the number of such expressions above it
// on its chain. The walk uses an explicit stack (the AST may be very deep) and
// returns as soon as the total exceeds limit or a node lies deeper than
// maxDepth AST nodes (tooDeep).
func compileCost(root *ast.Program, limit, maxDepth int) (total int, tooDeep bool) {
	stack := []costItem{{v: reflect.ValueOf(root)}}
	depth := 0 // the depth of the children being queued
	push := func(v reflect.Value, above int) {
		stack = append(stack, costItem{v: v, above: above, depth: depth})
	}
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		v := it.v
		depth = it.depth
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				push(v.Elem(), it.above)
			}
		case reflect.Slice:
			for i := v.Len() - 1; i >= 0; i-- {
				push(v.Index(i), 0)
			}
		case reflect.Struct:
			if v.Type().PkgPath() == astPkgPath {
				pushFields(v, "", false, 0, push)
			}
		case reflect.Pointer:
			if v.IsNil() || v.Elem().Kind() != reflect.Struct || v.Elem().Type().PkgPath() != astPkgPath {
				continue
			}
			if depth++; depth > maxDepth {
				return total, true
			}
			total += it.above
			if total > limit {
				return total, false
			}
			n := v.Interface()
			if re, ok := n.(*ast.RegExpLiteral); ok && regexpNesting(re.Pattern) > maxRegexpNesting {
				return total, true
			}
			field, chained := startChild(n)
			above := 0
			if chained {
				above = it.above + 1
			}
			pushFields(v.Elem(), field, chained, above, push)
		}
	}
	return total, false
}

// pushFields queues the AST children of struct s. The start child (named by
// field when chained) continues the current chain with above; every other
// child starts a chain of its own.
func pushFields(s reflect.Value, field string, chained bool, above int, push func(reflect.Value, int)) {
	t := s.Type()
	for i := t.NumField() - 1; i >= 0; i-- {
		f := t.Field(i)
		// DeclarationList repeats variable declarations that also appear in
		// the body; File is the source, not part of the tree.
		if !f.IsExported() || f.Name == "DeclarationList" || f.Name == "File" {
			continue
		}
		fv := s.Field(i)
		switch fv.Kind() {
		case reflect.Interface, reflect.Pointer, reflect.Slice, reflect.Struct:
		default:
			continue
		}
		if !chained {
			push(fv, 0)
			continue
		}
		switch {
		case field != "" && f.Name == field:
			push(fv, above)
		case field == "" && f.Name == "Sequence" && fv.Kind() == reflect.Slice && fv.Len() > 0:
			for j := fv.Len() - 1; j >= 1; j-- {
				push(fv.Index(j), 0)
			}
			push(fv.Index(0), above)
		default:
			push(fv, 0)
		}
	}
}

// regexpNesting returns the deepest group nesting of a regular expression
// pattern. Escaped characters and parentheses inside a class do not count.
func regexpNesting(pattern string) int {
	depth, deepest, class := 0, 0, false
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\':
			i++
		case class:
			class = c != ']'
		case c == '[':
			class = true
		case c == '(':
			if depth++; depth > deepest {
				deepest = depth
			}
		case c == ')' && depth > 0:
			depth--
		}
	}
	return deepest
}
