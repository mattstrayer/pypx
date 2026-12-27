package extractor

import (
	"github.com/pypx/goopy/ast"
	"github.com/pypx/goopy/model"
	"github.com/pypx/goopy/token"
)

// maxTypeDepth bounds how deep a TypeExpr tree goes. An annotation nested deeper than
// any real one is kept as a single name, so the tree stays shallow for whatever walks
// it later, in the API and in the browser.
const maxTypeDepth = 64

// exprToTypeExpr converts an AST expression to a model TypeExpr.
func exprToTypeExpr(expr ast.Expr) *model.TypeExpr {
	if expr == nil {
		return nil
	}
	switch expr.(type) {
	case *ast.Name, *ast.Constant:
		// Nothing below these to cut out of a rendering.
		return typeConv{}.convert(expr, 0)
	}
	// Rendering each level of a nested annotation again would copy it once per level,
	// quadratic in its depth. Render it once; the Raw of every part is then a piece
	// of that text, sharing its memory.
	text, spans := renderSpans(expr)
	return typeConv{text: text, spans: spans}.convert(expr, 0)
}

// typeConv converts expressions that were all rendered into text, whose spans are
// recorded.
type typeConv struct {
	text  string
	spans map[ast.Expr]textSpan
}

// raw returns what exprToString returns for expr, cut out of the rendering when expr
// is in it.
func (c typeConv) raw(expr ast.Expr) string {
	if n, ok := expr.(*ast.Name); ok {
		return n.Name
	}
	sp, ok := c.spans[expr]
	if !ok {
		return exprToString(expr)
	}
	if exprPrecedence(expr) >= precTest {
		return c.text[sp.start:sp.end]
	}
	// exprToString puts parentheses around what binds looser than a plain expression.
	if sp.parenthesized {
		return c.text[sp.outerStart:sp.outerEnd]
	}
	return "(" + c.text[sp.start:sp.end] + ")"
}

func (c typeConv) convert(expr ast.Expr, depth int) *model.TypeExpr {
	if expr == nil {
		return nil
	}
	if depth >= maxTypeDepth {
		raw := c.raw(expr)
		return &model.TypeExpr{Kind: model.TypeExprName, Name: raw, Raw: raw}
	}
	depth++

	switch e := expr.(type) {
	case *ast.Name:
		if e.Name == "None" {
			return &model.TypeExpr{Kind: model.TypeExprNone, Raw: "None"}
		}
		return &model.TypeExpr{Kind: model.TypeExprName, Name: e.Name, Raw: e.Name}

	case *ast.Constant:
		switch e.Kind {
		case "none":
			return &model.TypeExpr{Kind: model.TypeExprNone, Raw: "None"}
		case "ellipsis":
			return &model.TypeExpr{Kind: model.TypeExprEllipsis, Raw: "..."}
		default:
			return &model.TypeExpr{Kind: model.TypeExprLiteral, Value: e.Value, Raw: e.Lit}
		}

	case *ast.Attribute:
		// e.g., typing.Optional -> treat as the attr name for type resolution.
		attrName := e.Attr
		// For typing.X, treat as just X for type analysis purposes.
		if n, ok := e.Value.(*ast.Name); ok && isTypingModule(n.Name) {
			return c.convert(&ast.Name{Name: attrName}, depth)
		}
		raw := c.raw(expr)
		return &model.TypeExpr{Kind: model.TypeExprName, Name: raw, Raw: raw}

	case *ast.Subscript:
		typeName := c.typeName(e.Value)
		raw := c.raw(expr)

		switch typeName {
		case "Optional":
			inner := c.convert(e.Slice, depth)
			return &model.TypeExpr{
				Kind:     model.TypeExprOptional,
				Elements: []*model.TypeExpr{inner},
				Raw:      raw,
			}

		case "Union":
			elements := c.slice(e.Slice, depth)
			return &model.TypeExpr{
				Kind:     model.TypeExprUnion,
				Elements: elements,
				Raw:      raw,
			}

		case "Callable":
			// Callable[[arg_types], return_type]
			tuple, ok := e.Slice.(*ast.Tuple)
			if ok && len(tuple.Elts) == 2 {
				var argTypes []*model.TypeExpr
				if argList, ok := tuple.Elts[0].(*ast.List); ok {
					for _, arg := range argList.Elts {
						argTypes = append(argTypes, c.convert(arg, depth))
					}
				}
				retType := c.convert(tuple.Elts[1], depth)
				return &model.TypeExpr{
					Kind:    model.TypeExprCallable,
					Args:    argTypes,
					Returns: retType,
					Raw:     raw,
				}
			}
			// Fallback for malformed Callable.
			return &model.TypeExpr{Kind: model.TypeExprName, Name: raw, Raw: raw}

		case "Tuple":
			elements := c.slice(e.Slice, depth)
			return &model.TypeExpr{
				Kind:     model.TypeExprTuple,
				Name:     "Tuple",
				Elements: elements,
				Raw:      raw,
			}

		case "Literal":
			elements := c.slice(e.Slice, depth)
			return &model.TypeExpr{
				Kind:     model.TypeExprLiteral,
				Elements: elements,
				Raw:      raw,
			}

		default:
			// Generic type: list[int], Dict[str, int], etc.
			args := c.slice(e.Slice, depth)
			return &model.TypeExpr{
				Kind: model.TypeExprGeneric,
				Name: typeName,
				Args: args,
				Raw:  raw,
			}
		}

	case *ast.BinOp:
		raw := c.raw(expr)
		if e.Op == token.PIPE {
			return &model.TypeExpr{
				Kind:     model.TypeExprUnion,
				Elements: c.flattenUnion(expr, depth),
				Raw:      raw,
			}
		}
		// Other binary ops — just use raw string.
		return &model.TypeExpr{Kind: model.TypeExprName, Name: raw, Raw: raw}

	case *ast.Tuple:
		elements := make([]*model.TypeExpr, len(e.Elts))
		for i, elt := range e.Elts {
			elements[i] = c.convert(elt, depth)
		}
		return &model.TypeExpr{
			Kind:     model.TypeExprTuple,
			Elements: elements,
			Raw:      c.raw(expr),
		}

	case *ast.Starred:
		inner := c.convert(e.Value, depth)
		return &model.TypeExpr{
			Kind: model.TypeExprUnpack,
			Args: []*model.TypeExpr{inner},
			Raw:  "*" + inner.Raw,
		}

	case *ast.List:
		// A list in a type context (e.g., Callable[[int, str], bool] inner part).
		elements := make([]*model.TypeExpr, len(e.Elts))
		for i, elt := range e.Elts {
			elements[i] = c.convert(elt, depth)
		}
		return &model.TypeExpr{
			Kind:     model.TypeExprTuple,
			Elements: elements,
			Raw:      c.raw(expr),
		}

	default:
		raw := c.raw(expr)
		return &model.TypeExpr{Kind: model.TypeExprName, Name: raw, Raw: raw}
	}
}

// flattenUnion collects all elements of a chain of | operators. The chain is a spine
// down the left, a thousand links long at most, so it is walked with a loop: the
// members come out in source order, the leftmost first.
func (c typeConv) flattenUnion(expr ast.Expr, depth int) []*model.TypeExpr {
	var rights []ast.Expr
	left := expr
	for {
		binOp, ok := left.(*ast.BinOp)
		if !ok || binOp.Op != token.PIPE {
			break
		}
		rights = append(rights, binOp.Right)
		left = binOp.Left
	}
	result := make([]*model.TypeExpr, 0, len(rights)+1)
	result = c.appendMember(result, left, depth)
	for i := len(rights) - 1; i >= 0; i-- {
		result = c.appendMember(result, rights[i], depth)
	}
	return result
}

// appendMember adds a member of a union. A member that is itself a union, as in
// a | (b | c), contributes its own members.
func (c typeConv) appendMember(result []*model.TypeExpr, member ast.Expr, depth int) []*model.TypeExpr {
	if binOp, ok := member.(*ast.BinOp); ok && binOp.Op == token.PIPE {
		if depth >= maxTypeDepth {
			return append(result, c.convert(member, depth))
		}
		return append(result, c.flattenUnion(member, depth+1)...)
	}
	return append(result, c.convert(member, depth))
}

// slice converts a subscript slice expression to a slice of TypeExprs.
// Handles both single elements and tuples (comma-separated).
func (c typeConv) slice(slice ast.Expr, depth int) []*model.TypeExpr {
	if tuple, ok := slice.(*ast.Tuple); ok {
		result := make([]*model.TypeExpr, len(tuple.Elts))
		for i, elt := range tuple.Elts {
			result[i] = c.convert(elt, depth)
		}
		return result
	}
	return []*model.TypeExpr{c.convert(slice, depth)}
}

// typeName extracts the simple type name from an expression, resolving typing
// module prefixes (e.g., typing.Optional -> "Optional").
func (c typeConv) typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Name:
		return e.Name
	case *ast.Attribute:
		if n, ok := e.Value.(*ast.Name); ok && isTypingModule(n.Name) {
			return e.Attr
		}
	}
	return c.raw(expr)
}

// isTypingModule returns true if name is a known typing module name.
func isTypingModule(name string) bool {
	return name == "typing" || name == "typing_extensions" || name == "collections.abc"
}
