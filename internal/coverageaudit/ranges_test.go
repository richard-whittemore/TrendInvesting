package coverageaudit

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"testing"
)

// coverSpan is a half-open byte range in the physical source file
// (docs/development.md, "The uncovered-branch audit").
type coverSpan struct {
	start, end int
}

// coverCounter tracks the expected statement count and whether the profile
// supplied this span (docs/development.md, "The uncovered-branch audit").
type coverCounter struct {
	statements int
	seen       bool
}

// coverBuilder follows Go 1.27's cmd/cover/cover.go, recording counter spans
// and statement counts without instrumenting the source or retaining the AST
// (docs/development.md, "The uncovered-branch audit").
type coverBuilder struct {
	*sourceFile
	file *token.File
}

// index records cmd/cover spans for nonblank function declarations and
// outermost literals, walking only their bodies. Nested literals belong to
// that walk in full (docs/development.md, "The uncovered-branch audit").
func (c coverBuilder) index(t *testing.T, parsed *ast.File) {
	c.spans = make(map[coverSpan]coverCounter)
	ast.Inspect(parsed, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncDecl:
			if n.Name.Name != "_" && n.Body != nil {
				c.indexBody(t, n, n.Body)
			}
			return false
		case *ast.FuncLit:
			c.indexBody(t, n, n.Body)
			return false
		}
		return true
	})
}

// indexBody records counters for blocks and individual switch and select
// clauses, using the enclosing node to identify synthetic else blocks
// (docs/development.md, "The uncovered-branch audit").
func (c coverBuilder) indexBody(t *testing.T, fn ast.Node, body *ast.BlockStmt) {
	// cmd/cover's postFunc uses the adjusted basename for the entire body.
	name := filepath.Base(c.file.Position(fn.Pos()).Filename)
	if name != filepath.Base(c.file.Name()) {
		t.Fatalf("%s:%d: cmd/cover reports counters under %s", c.file.Name(), c.file.PositionFor(fn.Pos(), false).Line, name)
	}
	ast.PreorderStack(body, []ast.Node{fn}, func(node ast.Node, stack []ast.Node) bool {
		switch n := node.(type) {
		case *ast.BlockStmt:
			start := n.Lbrace
			switch parent := stack[len(stack)-1].(type) {
			case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				// Go instruments each clause and skips the enclosing body.
				return true
			case *ast.IfStmt:
				if parent.Else == n {
					start = c.elseStart(parent)
					// An empty block starts scanning one byte past the
					// synthetic brace. A slash immediately after else
					// puts that scan inside a comment our tokens omit.
					if len(n.List) == 0 && c.text[c.file.Offset(start)] == '/' {
						t.Fatalf("%s:%d: empty else counter starts inside a comment", c.file.Name(), c.file.PositionFor(start, false).Line)
					}
				}
			}
			c.addCounters(start, n.Rbrace+1, n.List, true)
		case *ast.IfStmt:
			if next, ok := n.Else.(*ast.IfStmt); ok {
				// Visit in cmd/cover wraps an else-if in a synthetic block.
				c.addCounters(c.elseStart(n), next.End(), []ast.Stmt{next}, true)
			}
		case *ast.CaseClause:
			c.addCounters(n.Colon+1, n.End(), n.Body, false)
		case *ast.CommClause:
			c.addCounters(n.Colon+1, n.End(), n.Body, false)
		}
		return true
	})
}

// elseStart locates cmd/cover's synthetic opening brace just past else,
// the next token after the then-body even across comments
// (docs/development.md, "The uncovered-branch audit").
func (c coverBuilder) elseStart(n *ast.IfStmt) token.Pos {
	i := c.tokenIndex(c.file.Offset(n.Body.End()))
	return c.file.Pos(c.tokens[i].end)
}

// addCounters partitions a statement list at changes of control flow.
// Only an unbroken ordinary block extends through its closing brace
// (docs/development.md, "The uncovered-branch audit").
func (c coverBuilder) addCounters(start, end token.Pos, list []ast.Stmt, braced bool) {
	if len(list) == 0 {
		if braced {
			start++
		}
		c.codeRanges(start, end, nil)
		return
	}
	list = slices.Clone(list)
	for len(list) > 0 {
		stop := end
		take := len(list)
		for i, stmt := range list {
			if label, ok := stmt.(*ast.LabeledStmt); ok && !controlStatement(label.Stmt) {
				// End before the label and process its statement separately.
				stop, take = label.Pos(), i
				list[i] = label.Stmt
				braced = false
				break
			}
			boundary, split := statementBoundary(stmt)
			if split {
				stop, take = boundary, i+1
				braced = false
				break
			}
			if !braced {
				stop = boundary
			}
		}
		if start != stop {
			c.codeRanges(start, stop, list[:take])
		}
		list = list[take:]
		if len(list) > 0 {
			start = list[0].Pos()
		}
	}
}

// controlStatement reports whether cmd/cover keeps a label attached to
// its loop, switch or select (docs/development.md, "The uncovered-branch audit").
func controlStatement(stmt ast.Stmt) bool {
	switch stmt.(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		return true
	}
	return false
}

// statementBoundary combines cmd/cover's statementBoundary and
// endsBasicSourceBlock. The first function literal in the inspected parts
// ends the range at its body. For range and type switch headers, cmd/cover
// inspects only RangeStmt.X and TypeSwitchStmt.Init, respectively
// (docs/development.md, "The uncovered-branch audit").
func statementBoundary(stmt ast.Stmt) (token.Pos, bool) {
	switch n := stmt.(type) {
	case *ast.BlockStmt:
		return n.Lbrace, true
	case *ast.BranchStmt:
		return n.End(), true
	case *ast.LabeledStmt:
		return statementBoundary(n.Stmt)
	case *ast.IfStmt:
		return beforeLiteral(n.Body.Lbrace, n.Init, n.Cond), true
	case *ast.ForStmt:
		return beforeLiteral(n.Body.Lbrace, n.Init, n.Cond, n.Post), true
	case *ast.RangeStmt:
		return beforeLiteral(n.Body.Lbrace, n.X), true
	case *ast.SwitchStmt:
		return beforeLiteral(n.Body.Lbrace, n.Init, n.Tag), true
	case *ast.TypeSwitchStmt:
		return beforeLiteral(n.Body.Lbrace, n.Init), true
	case *ast.SelectStmt:
		return n.Body.Lbrace, true
	case *ast.ExprStmt:
		if call, ok := n.X.(*ast.CallExpr); ok && len(call.Args) == 1 {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "panic" {
				return beforeLiteral(n.End(), n), true
			}
		}
	}
	end := beforeLiteral(stmt.End(), stmt)
	return end, end != stmt.End()
}

// beforeLiteral returns the opening brace of the first function literal
// in nodes, or end if absent (docs/development.md, "The uncovered-branch audit").
func beforeLiteral(end token.Pos, nodes ...ast.Node) token.Pos {
	for _, node := range nodes {
		if node == nil {
			continue
		}
		for child := range ast.Preorder(node) {
			if lit, ok := child.(*ast.FuncLit); ok {
				return lit.Body.Lbrace
			}
		}
	}
	return end
}

// codeRanges applies cmd/cover's codeRanges and mergeRangesWithinStatements
// in one pass over the block's tokens. A gap splits the range unless the
// next code token continues a statement in this very list. Braces alone
// never mark a line as code (docs/development.md, "The uncovered-branch audit").
func (c coverBuilder) codeRanges(start, end token.Pos, list []ast.Stmt) {
	lo, hi := c.file.Offset(start), c.file.Offset(end)
	first, lastLine := lo, 0
	record := func(limit int) {
		// cmd/cover counts statement starts in the half-open range.
		// Gaps merged inside a statement contain no other starts.
		n := statementIndex(c.file.Pos(limit), list) - statementIndex(c.file.Pos(first), list)
		c.spans[coverSpan{first, limit}] = coverCounter{statements: n}
	}
	for _, tok := range c.tokens[c.tokenIndex(lo):c.tokenIndex(hi)] {
		if tok.kind == token.LBRACE || tok.kind == token.RBRACE {
			continue
		}
		if lastLine == 0 {
			first = tok.start
		} else if tok.line > lastLine+1 && !insideStatement(c.file.Pos(tok.start), list) {
			record(c.lineStarts[lastLine])
			first = tok.start
		}
		lastLine = max(lastLine, tok.coverLine)
	}
	if lastLine == 0 {
		hi = lo
	} else if lastLine < len(c.lineStarts) {
		hi = min(hi, c.lineStarts[lastLine])
	}
	record(hi)
}

// statementIndex finds the first statement starting at or after pos, or
// len(list) if none does (cmd/cover, mergeRangesWithinStatements).
func statementIndex(pos token.Pos, list []ast.Stmt) int {
	return sort.Search(len(list), func(i int) bool { return list[i].Pos() >= pos })
}

// insideStatement reports whether pos lies strictly inside a statement in
// source order, so a line gap cannot split that statement's counter
// (docs/development.md, "The uncovered-branch audit").
func insideStatement(pos token.Pos, list []ast.Stmt) bool {
	i := statementIndex(pos, list)
	return i > 0 && pos < list[i-1].End()
}
