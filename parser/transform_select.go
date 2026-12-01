// transform_select.go: the SELECT query tree — query nodes, set
// operations, CTEs, result modifiers, GROUP BY and samples. Port of
// upstream's transform_select_node.cpp / transform_setop.cpp /
// transform_cte.cpp / transform_groupby.cpp / transform_sample.cpp.
package parser

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/sqlc-dev/darkwing/ast"
	"github.com/sqlc-dev/darkwing/internal/serialize"
)

func init() {
	register("SelectStatement", func(tc *transformContext, n tnode) ast.Stmt {
		return tc.transformSelectInternalStatement(n.sole())
	})
}

// invalidSpan marks synthesized nodes with no source location; the
// serializer renders it as DuckDB's INVALID_INDEX.
var invalidSpan = ast.Span{Start: -1, End: -1}

// transformSelectInternalStatement wraps a SelectStatementInternal node
// into a SelectStatement.
func (tc *transformContext) transformSelectInternalStatement(n tnode) *ast.SelectStatement {
	stmt := &ast.SelectStatement{Node: tc.transformSelectInternal(n)}
	stmt.SetSpan(n.span())
	return stmt
}

// SelectStatementInternal <- WithClause? SelectSetOpChain ResultModifiers?
func (tc *transformContext) transformSelectInternal(n tnode) ast.QueryNode {
	var ctes ast.CTEMap
	if wc, ok := n.child(0).opt(); ok {
		ctes = tc.transformWithClause(wc)
	}
	node := tc.transformSetOpChain(n.child(1))
	if rm, ok := n.child(2).opt(); ok {
		tc.applyResultModifiers(node, rm)
	}
	if len(ctes.Entries) > 0 {
		cteRef := node.CTEMapRef()
		cteRef.Entries = append(ctes.Entries, cteRef.Entries...)
	}
	return node
}

// ---- WITH clauses ------------------------------------------------------

// WithClause <- 'WITH' Recursive? List(WithStatement)
func (tc *transformContext) transformWithClause(n tnode) ast.CTEMap {
	_, recursive := n.child(1).opt()
	var out ast.CTEMap
	seen := map[string]bool{}
	for _, ws := range n.child(2).listElems() {
		name, cte := tc.transformWithStatement(ws, recursive)
		key := strings.ToLower(name)
		if seen[key] {
			raise("Duplicate CTE name %s", quoteIdent(name))
		}
		seen[key] = true
		out.Entries = append(out.Entries, ast.CTEMapEntry{Name: name, CTE: cte})
	}
	return out
}

// WithStatement <- ColIdOrString ColumnAliases? UsingKey? 'AS' Materialized? CTEBody
func (tc *transformContext) transformWithStatement(n tnode, recursive bool) (string, *ast.CommonTableExpr) {
	name := identifierText(n.child(0))
	cte := &ast.CommonTableExpr{Materialized: ast.CTEMaterializeDefault}
	cte.SetSpan(n.span())
	if cols, ok := n.child(1).opt(); ok {
		// ColumnAliases <- Parens(List(ColIdOrString))
		cte.Aliases = identifierList(cols.parens())
	}
	if uk, ok := n.child(2).opt(); ok {
		// UsingKey <- 'USING' 'KEY' Parens(TargetList)
		for _, e := range uk.child(2).parens().listElems() {
			cte.KeyTargets = append(cte.KeyTargets, tc.transformAliasedExpression(e))
		}
	}
	if mat, ok := n.child(4).opt(); ok {
		// Materialized <- 'NOT'? 'MATERIALIZED'
		if _, not := mat.child(0).opt(); not {
			cte.Materialized = ast.CTEMaterializeNever
		} else {
			cte.Materialized = ast.CTEMaterializeAlways
		}
	}
	// CTEBody <- CTESelectBody / CTEDMLBody
	_, body := n.child(5).sole().choice()
	switch body.name() {
	case "CTESelectBody":
		cte.Query = tc.transformSelectInternal(body.sole().parens())
	case "CTEDMLBody":
		cte.Query = dmlQueryNode(tc.transformStatement(body.sole().parens()))
	default:
		shapeError(body, "unknown CTE body")
	}
	if recursive {
		// port of ValidateRecursiveCTEQueryNode
		switch cte.Query.(type) {
		case *ast.CopyQueryNode:
			raise("Recursive CTEs with COPY statements are not supported")
		case *ast.InsertQueryNode, *ast.UpdateQueryNode, *ast.DeleteQueryNode:
			raise("Recursive CTEs with DML statements are not supported")
		}
		if setop, ok := cte.Query.(*ast.SetOperationNode); ok && setop.SetOpType == ast.SetOpUnion && len(setop.Inputs) >= 2 {
			// port of ToRecursiveCTE: modifiers on the union are invalid
			// (upstream checks the LIMIT and ORDER modifier types only, so
			// LIMIT n% passes — an upstream quirk kept as-is)
			for _, m := range setop.Modifiers {
				switch mod := m.(type) {
				case *ast.LimitModifier:
					if mod.LimitType != ast.LimitPercentage {
						raise("LIMIT or OFFSET in a recursive query is not allowed")
					}
				case *ast.OrderModifier:
					raise("ORDER BY in a recursive query is not allowed")
				}
			}
			rec := &ast.RecursiveCTENode{
				CTEName:    name,
				UnionAll:   setop.SetOpAll,
				Aliases:    cte.Aliases,
				KeyTargets: cte.KeyTargets,
			}
			rec.CTEs = setop.CTEs
			setop.CTEs = ast.CTEMap{}
			rec.SetSpan(ast.Span{Start: setop.Pos(), End: setop.End()})
			if len(setop.Inputs) == 2 {
				// the union's own (surviving) modifiers are dropped, like
				// upstream's binary case
				rec.Left, rec.Right = setop.Inputs[0], setop.Inputs[1]
			} else {
				// n-ary flattened union: right = last input, left = the
				// rest (keeping its modifiers)
				rec.Right = setop.Inputs[len(setop.Inputs)-1]
				setop.Inputs = setop.Inputs[:len(setop.Inputs)-1]
				rec.Left = setop
			}
			cte.Query = rec
		}
	}
	return name, cte
}

// dmlQueryNode wraps a statement parsed as a CTE body in its query-node
// form. Upstream allows SELECT and DML (with TRUNCATE landing in its
// delete-node form) and rejects everything else; a DML statement's own
// WITH clause moves onto the wrapping query node.
func dmlQueryNode(stmt ast.Stmt) ast.QueryNode {
	stmtSpan := ast.Span{Start: stmt.Pos(), End: stmt.End()}
	switch s := stmt.(type) {
	case *ast.SelectStatement:
		return s.Node
	case *ast.InsertStatement:
		n := &ast.InsertQueryNode{Insert: s}
		n.CTEs, s.CTEs = s.CTEs, ast.CTEMap{}
		n.SetSpan(stmtSpan)
		return n
	case *ast.UpdateStatement:
		n := &ast.UpdateQueryNode{Update: s}
		n.CTEs, s.CTEs = s.CTEs, ast.CTEMap{}
		n.SetSpan(stmtSpan)
		return n
	case *ast.DeleteStatement:
		n := &ast.DeleteQueryNode{Delete: s}
		n.CTEs, s.CTEs = s.CTEs, ast.CTEMap{}
		n.SetSpan(stmtSpan)
		return n
	case *ast.TruncateStatement:
		del := &ast.DeleteStatement{Table: s.Table}
		del.SetSpan(stmtSpan)
		n := &ast.DeleteQueryNode{Delete: del}
		n.SetSpan(stmtSpan)
		return n
	case *ast.CopyStatement:
		if s.Info != nil && s.Info.IsFrom {
			raise("COPY FROM cannot be used as a CTE body")
		}
		n := &ast.CopyQueryNode{Copy: s.Info}
		n.SetSpan(stmtSpan)
		return n
	}
	raise("A CTE body must be a SELECT, INSERT, UPDATE, DELETE, or COPY TO statement")
	return nil
}

// ---- set operation chains ---------------------------------------------

// SelectSetOpChain <- IntersectChain SelectSetOpChainTail*
func (tc *transformContext) transformSetOpChain(n tnode) ast.QueryNode {
	node := tc.transformIntersectChain(n.child(0))
	// the chain only extends the n-ary nodes it builds itself: an operand
	// that already is a set operation was written in parentheses and
	// resolves its own result type first (TransformSelectSetOpChain)
	chainNode := false
	for _, tail := range n.child(1).repeat() {
		// SelectSetOpChainTail <- SetopClause IntersectChain
		clause := tail.child(0)
		right := tc.transformIntersectChain(tail.child(1))
		node = tc.buildSetOp(node, right, clause, chainNode)
		chainNode = true
	}
	return node
}

// SetopClause <- SetopType DistinctOrAll? ByName?
// extend allows folding into left, a set operation this chain built.
func (tc *transformContext) buildSetOp(left, right ast.QueryNode, clause tnode, extend bool) ast.QueryNode {
	_, kind := clause.child(0).sole().choice()
	setopType := ast.SetOpUnion
	if kind.name() == "SetopExcept" {
		setopType = ast.SetOpExcept
	}
	all := false
	if da, ok := clause.child(1).opt(); ok {
		_, d := da.sole().choice()
		all = d.name() == "AllKeyword"
	}
	if _, byName := clause.child(2).opt(); byName {
		if setopType != ast.SetOpUnion {
			raise("BY NAME is only supported for UNION")
		}
		setopType = ast.SetOpUnionByName
	}
	// same-kind UNION chains flatten into one n-ary node (never EXCEPT
	// or INTERSECT, and never into a parenthesized operand)
	if extend && (setopType == ast.SetOpUnion || setopType == ast.SetOpUnionByName) {
		if ls, ok := left.(*ast.SetOperationNode); ok && ls.SetOpType == setopType && ls.SetOpAll == all {
			ls.Inputs = append(ls.Inputs, right)
			ls.SetSpan(ast.Span{Start: ls.Pos(), End: right.End()})
			return ls
		}
	}
	node := &ast.SetOperationNode{SetOpType: setopType, SetOpAll: all, Inputs: []ast.QueryNode{left, right}}
	node.SetSpan(ast.Span{Start: left.Pos(), End: right.End()})
	return node
}

// IntersectChain <- SelectAtom IntersectChainTail*
func (tc *transformContext) transformIntersectChain(n tnode) ast.QueryNode {
	node := tc.transformSelectAtom(n.child(0))
	for _, tail := range n.child(1).repeat() {
		// IntersectChainTail <- SetIntersectClause SelectAtom
		clause := tail.child(0) // 'INTERSECT' DistinctOrAll?
		right := tc.transformSelectAtom(tail.child(1))
		all := false
		if da, ok := clause.child(1).opt(); ok {
			_, d := da.sole().choice()
			all = d.name() == "AllKeyword"
		}
		setop := &ast.SetOperationNode{SetOpType: ast.SetOpIntersect, SetOpAll: all, Inputs: []ast.QueryNode{node, right}}
		setop.SetSpan(ast.Span{Start: node.Pos(), End: right.End()})
		node = setop
	}
	return node
}

// SelectAtom <- SelectParens / SelectStatementType
func (tc *transformContext) transformSelectAtom(n tnode) ast.QueryNode {
	_, alt := n.sole().choice()
	switch alt.name() {
	case "SelectParens":
		return tc.transformSelectInternal(alt.sole().parens())
	case "SelectStatementType":
		return tc.transformSelectStatementType(alt)
	}
	shapeError(alt, "unknown select atom")
	return nil
}

// SelectStatementType <- OptionalParensSimpleSelect / ValuesClause /
// DescribeStatement / TableStatement / PivotStatement / UnpivotStatement
func (tc *transformContext) transformSelectStatementType(n tnode) ast.QueryNode {
	_, alt := n.sole().choice()
	switch alt.name() {
	case "OptionalParensSimpleSelect":
		_, inner := alt.sole().choice()
		if inner.name() == "SimpleSelectParens" {
			return tc.transformSimpleSelect(inner.sole().parens())
		}
		return tc.transformSimpleSelect(inner)
	case "ValuesClause":
		ref := tc.transformValuesClause(alt)
		ref.Alias = "valueslist"
		return starSelect(ref, alt.span())
	case "DescribeStatement":
		return tc.transformDescribe(alt)
	case "TableStatement":
		// 'TABLE' BaseTableName — synthesized SELECT * FROM t, no locations
		ref := &ast.BaseTableRef{}
		tc.fillBaseTableName(ref, alt.child(1))
		ref.SetSpan(invalidSpan)
		return starSelect(ref, invalidSpan)
	case "PivotStatement":
		return tc.transformPivotStatement(alt)
	case "UnpivotStatement":
		return tc.transformUnpivotStatement(alt)
	}
	shapeError(alt, "unknown select statement type")
	return nil
}

// starSelect builds SELECT * FROM ref — the desugaring for VALUES,
// TABLE, PIVOT and SHOW forms.
func starSelect(ref ast.TableRef, sp ast.Span) *ast.SelectNode {
	star := &ast.StarExpression{}
	star.SetSpan(invalidSpan)
	node := &ast.SelectNode{
		SelectList:        []ast.Expr{star},
		FromTable:         ref,
		AggregateHandling: ast.StandardHandling,
	}
	node.SetSpan(sp)
	return node
}

// SimpleSelect <- SelectFrom WhereClause? GroupByClause? HavingClause?
// WindowClause? QualifyClause? SampleClause?
func (tc *transformContext) transformSimpleSelect(n tnode) ast.QueryNode {
	node := &ast.SelectNode{AggregateHandling: ast.StandardHandling}
	node.SetSpan(n.span())
	tc.pushWindowScope()
	defer tc.popWindowScope()

	// named windows resolve while transforming the select list, so the
	// WINDOW clause (child 4) is processed first
	if wc, ok := n.child(4).opt(); ok {
		// WindowClause <- 'WINDOW' List(WindowDefinition)
		for _, def := range wc.child(1).listElems() {
			// WindowDefinition <- Identifier 'AS' WindowFrameDefinition
			w := &ast.WindowExpression{
				FrameStart: ast.WindowUnboundedPreceding, FrameEnd: ast.WindowCurrentRowRange,
				ExcludeClause: ast.WindowExcludeNoOther,
			}
			tc.inWindowDefinition = true
			tc.transformWindowFrameDefinition(w, def.child(2))
			tc.inWindowDefinition = false
			tc.defineWindow(identifierText(def.child(0)), w)
		}
	}

	// SelectFrom <- SelectFromClause / FromSelectClause
	_, sf := n.child(0).sole().choice()
	var selectClause, fromClause tnode
	var hasSelect, hasFrom bool
	switch sf.name() {
	case "SelectFromClause":
		selectClause, hasSelect = sf.child(0), true
		fromClause, hasFrom = sf.child(1).opt()
	case "FromSelectClause":
		fromClause, hasFrom = sf.child(0), true
		selectClause, hasSelect = sf.child(1).opt()
	default:
		shapeError(sf, "unknown select-from")
	}

	if hasFrom {
		node.FromTable = tc.transformFromClause(fromClause)
	} else {
		empty := &ast.EmptyTableRef{}
		empty.SetSpan(invalidSpan)
		node.FromTable = empty
	}

	if hasSelect {
		// SelectClause <- 'SELECT' DistinctClause? TargetList?
		if dc, ok := selectClause.child(1).opt(); ok {
			tc.applyDistinct(node, dc)
		}
		tl, hasTargets := selectClause.child(2).opt()
		if !hasTargets {
			raise("SELECT clause without selection list")
		}
		for _, e := range tl.listElems() {
			node.SelectList = append(node.SelectList, tc.transformAliasedExpression(e))
		}
	} else {
		star := &ast.StarExpression{}
		star.SetSpan(invalidSpan)
		node.SelectList = []ast.Expr{star}
	}

	if wc, ok := n.child(1).opt(); ok {
		node.Where = tc.transformExpression(wc.child(1))
	}
	if gb, ok := n.child(2).opt(); ok {
		tc.transformGroupBy(node, gb)
	}
	if hv, ok := n.child(3).opt(); ok {
		node.Having = tc.transformExpression(hv.child(1))
	}
	if qc, ok := n.child(5).opt(); ok {
		node.Qualify = tc.transformExpression(qc.child(1))
	}
	if sc, ok := n.child(6).opt(); ok {
		node.Sample = tc.transformSampleClause(sc)
	}
	return node
}

// applyDistinct appends the DISTINCT modifier.
// DistinctClause <- DistinctOn / DistinctAll
func (tc *transformContext) applyDistinct(node *ast.SelectNode, n tnode) {
	_, alt := n.sole().choice()
	if alt.name() != "DistinctOn" {
		return // ALL is the default
	}
	mod := &ast.DistinctModifier{}
	mod.SetSpan(alt.span())
	if targets, ok := alt.child(1).opt(); ok {
		mod.DistinctOnTargets = tc.transformExpressionList(targets.child(1).parens())
	}
	node.Modifiers = append(node.Modifiers, mod)
}

// AliasedExpression <- ColIdExpression / ExpressionAsCollabel / ExpressionOptIdentifier
func (tc *transformContext) transformAliasedExpression(n tnode) ast.Expr {
	_, alt := n.sole().choice()
	switch alt.name() {
	case "ColIdExpression":
		// prefix alias: `alias: expr`
		expr := tc.transformExpression(alt.child(2))
		expr.SetAlias(identifierText(alt.child(0)))
		return expr
	case "ExpressionAsCollabel":
		expr := tc.transformExpression(alt.child(0))
		expr.SetAlias(identifierText(alt.child(2)))
		return expr
	case "ExpressionOptIdentifier":
		expr := tc.transformExpression(alt.child(0))
		if id, ok := alt.child(1).opt(); ok {
			expr.SetAlias(identifierText(id))
		}
		return expr
	}
	shapeError(alt, "unknown aliased expression")
	return nil
}

// ---- GROUP BY ----------------------------------------------------------

// GroupByClause <- 'GROUP' 'BY' GroupByExpressions
func (tc *transformContext) transformGroupBy(node *ast.SelectNode, n tnode) {
	_, alt := n.child(2).sole().choice()
	if alt.name() == "GroupByAll" {
		node.AggregateHandling = ast.ForceAggregates
		return
	}
	// GROUP BY * is another spelling of GROUP BY ALL
	if elems := alt.sole().listElems(); len(elems) == 1 {
		if star, ok := tc.peekBareStar(elems[0]); ok && star {
			node.AggregateHandling = ast.ForceAggregates
			return
		}
	}
	// GroupByList <- List(GroupByExpression); each entry contributes a
	// list of grouping sets, combined as a cross product (upstream's
	// transform_group_by.cpp).
	sets := []ast.GroupingSet{{}}
	for _, entry := range alt.sole().listElems() {
		entrySets := tc.transformGroupByExpressionEntry(node, entry)
		checkGroupingSetMax(len(sets) * len(entrySets))
		var combined []ast.GroupingSet
		for _, base := range sets {
			for _, es := range entrySets {
				combined = append(combined, mergeSet(base, es))
			}
		}
		sets = combined
	}
	node.GroupSets = sets
}

// maxGroupingSets is upstream's grouping set cap.
const maxGroupingSets = 65535

func checkGroupingSetMax(count int) {
	if count > maxGroupingSets {
		raise("Maximum grouping set count of %d exceeded", maxGroupingSets)
	}
}

func mergeSet(a, b ast.GroupingSet) ast.GroupingSet {
	return normalizeSet(append(append(ast.GroupingSet{}, a...), b...))
}

// normalizeSet sorts and deduplicates a grouping set (upstream stores
// std::set<idx_t>).
func normalizeSet(s ast.GroupingSet) ast.GroupingSet {
	sort.Ints(s)
	out := ast.GroupingSet{}
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// peekBareStar reports whether a GroupByExpression entry is a bare `*`
// (ExpressionIsEmptyStar: a qualified `t.*` counts too).
func (tc *transformContext) peekBareStar(n tnode) (bool, bool) {
	_, alt := n.sole().choice()
	if alt.name() != "GroupByBaseExpression" {
		return false, false
	}
	expr := tc.transformExpression(alt.sole())
	star, ok := expr.(*ast.StarExpression)
	if !ok || star.Columns || star.Expr != nil ||
		len(star.ExcludeList) != 0 || len(star.ReplaceList) != 0 ||
		len(star.QualifiedExcludeList) != 0 || len(star.RenameList) != 0 {
		return false, false
	}
	return true, true
}

// groupByUnit registers one GROUP BY element: a parenthesized list
// (parsed as a row constructor) expands into its parts, all in one
// grouping set.
func (tc *transformContext) groupByUnit(node *ast.SelectNode, expr ast.Expr) ast.GroupingSet {
	if row, ok := expr.(*ast.FunctionExpression); ok && row.FunctionName == "row" &&
		row.Schema == "" && !row.IsOperator && len(row.Arguments) > 0 {
		set := ast.GroupingSet{}
		for _, a := range row.Arguments {
			set = append(set, addGroupExpression(node, a.Expr))
		}
		return normalizeSet(set)
	}
	return ast.GroupingSet{addGroupExpression(node, expr)}
}

// addGroupExpression appends expr to the group list, returning its
// index; a structurally identical expression reuses its earlier index
// (upstream deduplicates group expressions).
func addGroupExpression(node *ast.SelectNode, expr ast.Expr) int {
	fp := serialize.Fingerprint(expr)
	for i, e := range node.GroupExpressions {
		if serialize.Fingerprint(e) == fp {
			return i
		}
	}
	node.GroupExpressions = append(node.GroupExpressions, expr)
	return len(node.GroupExpressions) - 1
}

// GroupByExpression <- EmptyGroupingItem / CubeOrRollupClause /
// GroupingSetsClause / GroupByBaseExpression
func (tc *transformContext) transformGroupByExpressionEntry(node *ast.SelectNode, n tnode) []ast.GroupingSet {
	_, alt := n.sole().choice()
	switch alt.name() {
	case "EmptyGroupingItem":
		return []ast.GroupingSet{{}}
	case "GroupByBaseExpression":
		return []ast.GroupingSet{tc.groupByUnit(node, tc.transformExpression(alt.sole()))}
	case "CubeOrRollupClause":
		// CubeOrRollup Parens(List(Expression)?): each element is one
		// unit (a parenthesized list counts as a single unit)
		_, kind := alt.child(0).sole().choice()
		var units []ast.GroupingSet
		if list, ok := alt.child(1).parens().opt(); ok {
			for _, e := range list.listElems() {
				units = append(units, tc.groupByUnit(node, tc.transformExpression(e)))
			}
		}
		if len(units) == 0 {
			raise("CUBE or ROLLUP column list cannot be empty")
		}
		if kind.name() == "CubeKeyword" {
			// port of CheckGroupingSetCubes: cap before expanding
			combinations := 1
			for range units {
				combinations *= 2
				checkGroupingSetMax(combinations)
			}
			return normalizeSets(cubeSets(units))
		}
		return normalizeSets(rollupSets(units))
	case "GroupingSetsClause":
		// 'GROUPING' 'SETS' Parens(List(GroupByExpression))
		var out []ast.GroupingSet
		for _, e := range alt.child(2).parens().listElems() {
			out = append(out, tc.transformGroupByExpressionEntry(node, e)...)
		}
		return out
	}
	shapeError(alt, "unknown group-by expression")
	return nil
}

func normalizeSets(sets []ast.GroupingSet) []ast.GroupingSet {
	for i := range sets {
		sets[i] = normalizeSet(sets[i])
	}
	return sets
}

// rollupSets returns increasing prefixes — (), (0), (0,1) — matching
// upstream's serialization order. Units are unioned in order.
func rollupSets(units []ast.GroupingSet) []ast.GroupingSet {
	out := []ast.GroupingSet{{}}
	prefix := ast.GroupingSet{}
	for _, u := range units {
		prefix = append(prefix, u...)
		out = append(out, append(ast.GroupingSet{}, prefix...))
	}
	return out
}

// cubeSets returns all unit subsets in upstream's DFS pre-order: (),
// (0), (0,1), (1) for two units.
func cubeSets(units []ast.GroupingSet) []ast.GroupingSet {
	var out []ast.GroupingSet
	var walk func(prefix ast.GroupingSet, from int)
	walk = func(prefix ast.GroupingSet, from int) {
		out = append(out, append(ast.GroupingSet{}, prefix...))
		for i := from; i < len(units); i++ {
			walk(append(prefix, units[i]...), i+1)
		}
	}
	walk(ast.GroupingSet{}, 0)
	return out
}

// ---- result modifiers --------------------------------------------------

// ResultModifiers <- OrderByClause? LimitOffset?
func (tc *transformContext) applyResultModifiers(node ast.QueryNode, n tnode) {
	mods := node.ModifiersRef()
	if ob, ok := n.child(0).opt(); ok {
		om := &ast.OrderModifier{Orders: tc.transformOrderByClause(ob)}
		om.SetSpan(ob.span())
		*mods = append(*mods, om)
	}
	if lo, ok := n.child(1).opt(); ok {
		*mods = append(*mods, tc.transformLimitOffset(lo)...)
	}
}

// transformOrderByClause handles OrderByClause ('ORDER' 'BY'
// OrderByExpressions).
func (tc *transformContext) transformOrderByClause(n tnode) []ast.OrderByNode {
	_, alt := n.child(2).sole().choice()
	switch alt.name() {
	case "OrderByAll":
		// ORDER BY ALL DescOrAsc? NullsFirstOrLast? — upstream represents
		// ALL as a synthesized COLUMNS(*) star
		star := &ast.StarExpression{Columns: true}
		star.SetSpan(invalidSpan)
		return []ast.OrderByNode{{
			Type:       orderTypeOf(alt.child(1)),
			NullOrder:  nullOrderOf(alt.child(2)),
			Expression: star,
		}}
	case "OrderByExpressionList":
		var out []ast.OrderByNode
		for _, e := range alt.sole().listElems() {
			// OrderByExpression <- Expression DescOrAsc? NullsFirstOrLast?
			out = append(out, ast.OrderByNode{
				Type:       orderTypeOf(e.child(1)),
				NullOrder:  nullOrderOf(e.child(2)),
				Expression: tc.transformExpression(e.child(0)),
			})
		}
		return out
	}
	shapeError(alt, "unknown order-by expressions")
	return nil
}

func orderTypeOf(n tnode) ast.OrderType {
	da, ok := n.opt()
	if !ok {
		return ast.OrderDefault
	}
	_, alt := da.sole().choice()
	if alt.name() == "DescendingOrder" {
		return ast.OrderDescending
	}
	return ast.OrderAscending
}

func nullOrderOf(n tnode) ast.NullOrder {
	nf, ok := n.opt()
	if !ok {
		return ast.NullOrderDefault
	}
	_, alt := nf.sole().choice()
	if alt.name() == "NullsFirst" {
		return ast.NullsFirst
	}
	return ast.NullsLast
}

// LimitOffset <- LimitOffsetClause / OffsetFetchClause / OffsetLimitClause /
// FetchOffsetClause / FetchOnlyClause
func (tc *transformContext) transformLimitOffset(n tnode) []ast.ResultModifier {
	_, alt := n.sole().choice()
	mod := &ast.LimitModifier{LimitType: ast.LimitRowCount}
	mod.SetSpan(alt.span())
	switch alt.name() {
	case "LimitOffsetClause":
		tc.applyLimitClause(mod, alt.child(0))
		if oc, ok := alt.child(1).opt(); ok {
			mod.Offset = tc.transformOffsetValue(oc)
		}
	case "OffsetLimitClause":
		mod.Offset = tc.transformOffsetValue(alt.child(0))
		if lc, ok := alt.child(1).opt(); ok {
			tc.applyLimitClause(mod, lc)
		}
	case "OffsetFetchClause":
		mod.Offset = tc.transformOffsetValue(alt.child(0))
		mod.Limit = tc.transformFetchValue(alt.child(1))
	case "FetchOffsetClause":
		// FetchClause OffsetClause (v2.0)
		mod.Limit = tc.transformFetchValue(alt.child(0))
		mod.Offset = tc.transformOffsetValue(alt.child(1))
	case "FetchOnlyClause":
		mod.Limit = tc.transformFetchValue(alt.sole())
	default:
		shapeError(alt, "unknown limit/offset")
	}
	return []ast.ResultModifier{mod}
}

// applyLimitClause fills limit/limit-type from a LimitClause
// ('LIMIT' LimitValue).
func (tc *transformContext) applyLimitClause(mod *ast.LimitModifier, n tnode) {
	_, alt := n.child(1).sole().choice()
	switch alt.name() {
	case "LimitAll":
		// LIMIT ALL is an explicit NULL limit
		mod.Limit = constExpr(invalidSpan, ast.Value{Type: ast.LogicalType{ID: "NULL"}, IsNull: true, Kind: ast.ValueNull})
	case "LimitLiteralPercent":
		mod.Limit = numberConstant(invalidSpan, alt.child(0).number())
		mod.LimitType = ast.LimitPercentage
	case "LimitExpression":
		// Expression '%'?
		mod.Limit = tc.transformExpression(alt.child(0))
		if _, pct := alt.child(1).opt(); pct {
			mod.LimitType = ast.LimitPercentage
		}
	default:
		shapeError(alt, "unknown limit value")
	}
}

// OffsetValue <- Expression RowOrRows?
func (tc *transformContext) transformOffsetValue(n tnode) ast.Expr {
	return tc.transformExpression(n.child(1).child(0))
}

// FetchClause <- FetchClauseWithoutValue / FetchClauseWithValue
// FetchClauseWithValue <- 'FETCH' FirstOrNext FetchValue RowOrRows 'ONLY'
// FetchClauseWithoutValue <- 'FETCH' FirstOrNext RowOrRows 'ONLY' fetches
// one row (TransformFetchClauseWithoutValue: a location-free 1).
func (tc *transformContext) transformFetchValue(n tnode) ast.Expr {
	_, alt := n.sole().choice()
	if alt.name() == "FetchClauseWithoutValue" {
		return intConst(invalidSpan, 1)
	}
	return tc.transformExpression(alt.child(2).sole())
}

// ---- SHOW / DESCRIBE / SUMMARIZE --------------------------------------

// specialShowNames are the unqualified SHOW/DESCRIBE targets that stay
// symbolic (SHOW TABLES, SHOW DATABASES, ...) instead of describing a
// relation.
var specialShowNames = map[string]bool{
	"tables":    true,
	"databases": true,
	"schemas":   true,
	"variables": true,
}

// DescribeStatement <- ShowExternalResourceTypes / ShowExternalResources /
// ShowTables / ShowDeprecatedSelect / DescribeSelect / ShowAllTables /
// ShowByName / DescribeByName
// Port of transformer/transform_describe.cpp. All SHOW/DESCRIBE
// desugaring uses synthesized (location-free) nodes, mirroring upstream.
func (tc *transformContext) transformDescribe(n tnode) ast.QueryNode {
	_, alt := n.sole().choice()
	switch alt.name() {
	case "ShowExternalResources":
		return tc.transformShowExternalResources(alt)
	case "ShowExternalResourceTypes":
		// ShowRule 'EXTERNAL' 'RESOURCE' 'TYPES'
		return tableFunctionSelect("duckdb_external_resource_types", nil)
	}
	ref := &ast.ShowRef{}
	ref.SetSpan(invalidSpan)
	switch alt.name() {
	case "ShowDeprecatedSelect":
		// ShowRule SelectStatementInternal
		ref.ShowType = ast.ShowTypeShow
		ref.Query = tc.transformSelectInternal(alt.child(1))
	case "DescribeSelect":
		// DescribeOrSummarize SelectStatementInternal
		ref.ShowType = describeOrSummarize(alt.child(0))
		ref.Query = tc.transformSelectInternal(alt.child(1))
	case "ShowAllTables":
		setShowAllTables(ref)
	case "ShowByName":
		// ShowRule ShowTarget?
		ref.ShowType = ast.ShowTypeShow
		tc.buildShowByName(ref, alt.child(1))
	case "DescribeByName":
		// DescribeOrSummarize DescribeTarget?
		ref.ShowType = describeOrSummarize(alt.child(0))
		tc.buildDescribeByName(ref, alt.child(1))
	case "ShowTables":
		// ShowOrDescribe 'TABLES' 'FROM' QualifiedName
		// The whole (possibly nested) name is the qualification of an
		// empty table name: QualifiedName(qualified_name.Path(), "").
		ref.ShowType = ast.ShowTypeShowFrom
		quals, name := tc.transformQualifiedNamePath(alt.child(3))
		qn := newQualifiedName(append(quals, name))
		ref.CatalogName, ref.SchemaName, ref.Qualification = qn.catalog, qn.schema, qn.path
	default:
		shapeError(alt, "unknown describe statement")
	}
	return starSelect(ref, invalidSpan)
}

// ShowExternalResources <- ShowRule 'ALL'? 'EXTERNAL' 'RESOURCES' ShowExternalResourcesType?
// ShowExternalResourcesType <- 'WITH' 'TYPE' ExternalResourceType
// SHOW [ALL] EXTERNAL RESOURCES [WITH TYPE t] is the query
// SELECT * FROM duckdb_external_resources(discover := true, type := t)
// (TransformShowExternalResources), so it works as a subquery too.
func (tc *transformContext) transformShowExternalResources(n tnode) ast.QueryNode {
	var args []ast.FunctionArgument
	named := func(name string, value ast.Expr) {
		value.SetAlias(name)
		args = append(args, ast.FunctionArgument{Name: name, Expr: value})
	}
	if _, ok := n.child(1).opt(); ok {
		named("discover", boolConst(invalidSpan, true))
	}
	if typ, ok := n.child(4).opt(); ok {
		named("type", stringConst(invalidSpan, externalResourceType(typ.child(2))))
	}
	return tableFunctionSelect("duckdb_external_resources", args)
}

// tableFunctionSelect builds SELECT * FROM name(args), every node
// location-free.
func tableFunctionSelect(name string, args []ast.FunctionArgument) ast.QueryNode {
	fn := &ast.FunctionExpression{FunctionName: name, Arguments: args}
	fn.SetSpan(invalidSpan)
	ref := &ast.TableFunctionRef{Function: fn}
	ref.SetSpan(invalidSpan)
	return starSelect(ref, invalidSpan)
}

// describeOrSummarize maps DescribeOrSummarize <- DescribeRule / Summarize.
func describeOrSummarize(n tnode) ast.ShowType {
	if _, alt := n.sole().choice(); alt.name() == "Summarize" {
		return ast.ShowTypeSummary
	}
	return ast.ShowTypeDescribe
}

// setShowAllTables configures the "list all tables" form (bare
// SHOW/DESCRIBE and SHOW ALL TABLES).
func setShowAllTables(ref *ast.ShowRef) {
	ref.TableName = "__show_tables_expanded"
	ref.ShowType = ast.ShowTypeShowSpecial
}

// describeTarget is upstream's DescribeTarget: a string-literal table
// name, a relation, or nothing.
type describeTarget struct {
	isTableName bool
	tableName   string
	table       *ast.BaseTableRef
}

// transformDescribeTarget maps the target alternatives shared by
// ShowTarget and DescribeTarget.
func (tc *transformContext) transformDescribeTarget(alt tnode) describeTarget {
	switch alt.name() {
	case "DescribeBaseTableName", "ShowDeprecatedQualifiedTableName":
		btr := &ast.BaseTableRef{}
		btr.SetSpan(invalidSpan)
		inner := alt.sole()
		if inner.name() == "QualifiedTableName" {
			// fillBaseTableName expects a BaseTableName-shaped choice
			_, q := inner.sole().choice()
			tc.fillQualifiedTable(btr, q)
		} else {
			tc.fillBaseTableName(btr, inner)
		}
		return describeTarget{table: btr}
	case "ShowSettingName":
		// a bare name: tried as a setting first, then as a table
		btr := &ast.BaseTableRef{TableName: identifierText(alt)}
		btr.SetSpan(invalidSpan)
		return describeTarget{table: btr}
	case "DescribeStringLiteral":
		s := identifierText(alt)
		if s == "" {
			raise("Expected a table name, but got an empty string")
		}
		return describeTarget{isTableName: true, tableName: s}
	case "ShowSpecialForm":
		// keyword-only alternative: no target (autocomplete aid)
		return describeTarget{}
	}
	shapeError(alt, "unknown describe target")
	return describeTarget{}
}

// fillQualifiedTable fills a ref from a QualifiedTableName alternative
// (CatalogReservedSchemaTable / SchemaReservedTable).
func (tc *transformContext) fillQualifiedTable(ref *ast.BaseTableRef, alt tnode) {
	tc.fillTableNameAlt(ref, alt)
}

// trySetSpecialShowForm ports TrySetSpecialShowForm: an unqualified
// DATABASES/SCHEMAS/TABLES/VARIABLES target is a special form.
func trySetSpecialShowForm(ref *ast.ShowRef, rel *ast.BaseTableRef) bool {
	if rel.SchemaName != "" {
		return false
	}
	name := strings.ToLower(rel.TableName)
	if !specialShowNames[name] {
		return false
	}
	ref.TableName = "\"" + name + "\""
	ref.ShowType = ast.ShowTypeShowSpecial
	return true
}

// buildShowByName ports BuildShowByName (SHOW is settings-first).
func (tc *transformContext) buildShowByName(ref *ast.ShowRef, targetNode tnode) {
	var target describeTarget
	if t, ok := targetNode.opt(); ok {
		_, alt := t.sole().choice()
		target = tc.transformDescribeTarget(alt)
	}
	switch {
	case !target.isTableName && target.table == nil:
		// bare SHOW lists all tables
		setShowAllTables(ref)
	case target.isTableName:
		ref.TableName = target.tableName
	case trySetSpecialShowForm(ref, target.table):
	case target.table.SchemaName != "":
		// SHOW cat.tbl (deprecated) describes the table via a query
		ref.CatalogName = target.table.CatalogName
		ref.SchemaName = target.table.SchemaName
		ref.TableName = target.table.TableName
		ref.Qualification = target.table.Qualification
		ref.Query = starSelect(target.table, invalidSpan)
	default:
		ref.TableName = target.table.TableName
	}
}

// buildDescribeByName ports BuildDescribeByName (DESCRIBE/SUMMARIZE always
// describe a relation or query).
func (tc *transformContext) buildDescribeByName(ref *ast.ShowRef, targetNode tnode) {
	var target describeTarget
	if t, ok := targetNode.opt(); ok {
		_, alt := t.sole().choice()
		target = tc.transformDescribeTarget(alt)
	}
	switch {
	case !target.isTableName && target.table == nil:
		if ref.ShowType == ast.ShowTypeSummary {
			raise("Expected table name with SUMMARIZE")
		}
		setShowAllTables(ref)
	case target.isTableName:
		ref.TableName = target.tableName
	case trySetSpecialShowForm(ref, target.table):
	default:
		ref.Query = starSelect(target.table, invalidSpan)
	}
}

// ---- samples -----------------------------------------------------------

// SampleClause <- (TableSample / UsingSample) SampleEntry
func (tc *transformContext) transformSampleClause(n tnode) *ast.SampleOptions {
	s := &ast.SampleOptions{Seed: -1}
	s.SetSpan(n.span())
	// SampleEntry <- SampleEntryFunction / SampleEntryCount
	_, entry := n.child(1).sole().choice()
	switch entry.name() {
	case "SampleEntryCount":
		// SampleCount Parens(SampleProperties)?
		tc.applySampleCount(s, entry.child(0), "")
		if props, ok := entry.child(1).opt(); ok {
			// SampleProperties <- ColId (',' SampleSeed)?
			inner := props.parens()
			s.Method = formatSampleMethod(identifierText(inner.child(0)))
			if seedPart, ok := inner.child(1).opt(); ok {
				s.Seed = parseSeed(seedPart.child(1).sole().number())
				s.Repeatable = true
			}
		}
	case "SampleEntryFunction":
		// SampleFunction? Parens(SampleCount) RepeatableSample?
		method := ""
		if fn, ok := entry.child(0).opt(); ok {
			method = identifierText(fn.sole())
		}
		tc.applySampleCount(s, entry.child(1).parens(), method)
		if rep, ok := entry.child(2).opt(); ok {
			// RepeatableSample <- 'REPEATABLE' Parens(SampleSeed)
			s.Seed = parseSeed(rep.child(1).parens().sole().number())
			s.Repeatable = true
		}
	default:
		shapeError(entry, "unknown sample entry")
	}
	return s
}

// parseSeed ports TransformSampleSeed: the literal is cast to idx_t
// (Value::GetValue<idx_t>), and since v2.0.1 a seed that does not fit a
// signed 64-bit integer is a ParserException (it would otherwise read as
// "no seed"). A literal the cast rejects fails post-parse upstream (a
// conversion error), so darkwing accepts it with no seed.
func parseSeed(text string) int64 {
	digits := strings.ReplaceAll(text, "_", "")
	if u, err := strconv.ParseUint(digits, 10, 64); err == nil {
		if u > math.MaxInt64 {
			raise("REPEATABLE seed %d is out of range, the maximum is %d", u, int64(math.MaxInt64))
		}
		return int64(u)
	}
	if f, err := strconv.ParseFloat(digits, 64); err == nil {
		r := math.Round(f)
		if r >= 0 && r <= math.MaxInt64 {
			return int64(r)
		}
		if r > math.MaxInt64 && r <= math.MaxUint64 {
			raise("REPEATABLE seed %d is out of range, the maximum is %d", uint64(r), int64(math.MaxInt64))
		}
	}
	return -1
}

// applySampleCount fills size/percentage/method from a SampleCount node.
// SampleCount <- SampleValue SampleUnit?
func (tc *transformContext) applySampleCount(s *ast.SampleOptions, n tnode, method string) {
	value := n.child(0)
	isPercent := false
	hasUnit := false
	if unit, ok := n.child(1).opt(); ok {
		hasUnit = true
		_, u := unit.sole().choice()
		isPercent = u.name() == "SamplePercentage"
	}
	_ = hasUnit // a bare count is a row count
	s.IsPercentage = isPercent
	_, v := value.sole().choice()
	if v.name() != "NumberLiteral" {
		raise("parameters are not supported in SAMPLE clauses yet")
	}
	text := v.number()
	if isPercent {
		f, err := strconv.ParseFloat(text, 64)
		if err != nil {
			raise("invalid sample size")
		}
		if f < 0 || f > 100 {
			raise("Sample sample_size %f out of range, must be between 0 and 100", f)
		}
		s.SampleSize = ast.Value{Type: ast.LogicalType{ID: "DOUBLE"}, Kind: ast.ValueDouble, Float64: f}
		if method == "" {
			method = "system"
		}
	} else {
		iv, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			raise("invalid sample size")
		}
		// upstream caps row counts at SampleOptions::MAX_SAMPLE_ROWS
		const maxSampleRows = 1000000000
		if iv < 0 || iv > maxSampleRows {
			raise("Sample rows %d out of range, must be between 0 and %d", iv, maxSampleRows)
		}
		s.SampleSize = ast.Value{Type: ast.LogicalType{ID: "BIGINT"}, Kind: ast.ValueInt64, Int64: iv}
		if method == "" {
			method = "reservoir"
		}
	}
	s.Method = formatSampleMethod(method)
}

// formatSampleMethod capitalizes the method name the way DuckDB
// serializes it ("System", "Reservoir", "Bernoulli").
func formatSampleMethod(m string) ast.SampleMethod {
	if m == "" {
		return ""
	}
	lower := strings.ToLower(m)
	return ast.SampleMethod(strings.ToUpper(lower[:1]) + lower[1:])
}

// normalizeKeyword upper-cases a keyword spelling for comparisons.
func normalizeKeyword(s string) string { return strings.ToUpper(s) }
