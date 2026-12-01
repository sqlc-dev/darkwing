package matcher

import (
	"fmt"
	"strings"

	"github.com/sqlc-dev/darkwing/internal/grammar"
)

// factory compiles grammar rules into a matcher tree. Port of
// MatcherFactory (matcher_factory.cpp): each rule's expression tree
// (grammar.Expression) maps one-to-one onto list, choice, optional and
// repeat matchers, with references resolved to the cached rule matchers
// and the rule overrides.
type factory struct {
	grammar *grammar.Grammar
	// matchers caches rule matchers by rule name and holds the rule
	// overrides (upstream: string_map_t<reference<Matcher>>, case
	// sensitive).
	matchers map[string]matcher
	// keywords caches keyword matchers case-insensitively.
	keywords map[string]*keywordMatcher
	// memoized is the set of packrat-memoized rule names.
	memoized map[string]bool
	nextID   int
}

func newFactory(g *grammar.Grammar) *factory {
	return &factory{
		grammar:  g,
		matchers: make(map[string]matcher),
		keywords: make(map[string]*keywordMatcher),
		memoized: make(map[string]bool),
	}
}

// alloc assigns the packrat identity (upstream: MatcherAllocator).
func (f *factory) alloc(m matcher) matcher {
	m.meta().id = f.nextID
	f.nextID++
	return m
}

func (f *factory) newList() *listMatcher {
	m := &listMatcher{}
	f.alloc(m)
	return m
}

func (f *factory) newListWith(children []matcher) *listMatcher {
	m := &listMatcher{children: children}
	f.alloc(m)
	return m
}

func (f *factory) newChoice(children []matcher) *choiceMatcher {
	m := &choiceMatcher{children: children}
	f.alloc(m)
	return m
}

func (f *factory) newOptional(child matcher) *optionalMatcher {
	m := &optionalMatcher{child: child}
	f.alloc(m)
	return m
}

func (f *factory) newRepeat(element matcher) *repeatMatcher {
	m := &repeatMatcher{element: element}
	f.alloc(m)
	return m
}

func (f *factory) keyword(text string) *keywordMatcher {
	key := strings.ToLower(text)
	if m, ok := f.keywords[key]; ok {
		return m
	}
	m := &keywordMatcher{keyword: text}
	f.alloc(m)
	f.keywords[key] = m
	return m
}

// addRuleOverride installs a special-token matcher for a rule, replacing
// its grammar definition. Port of MatcherFactory::AddRuleOverride.
func (f *factory) addRuleOverride(name string, m matcher) {
	f.alloc(m)
	if f.memoized[name] {
		m.meta().memoized = true
	}
	if f.grammar.Rule(name) != nil {
		m.meta().setRule(name)
	} else if m.meta().name == "" {
		m.meta().name = name
	}
	f.matchers[name] = m
}

// createMatcher builds (and caches) the matcher for a rule, recursively
// building referenced rules. params carries macro arguments for
// parameterized rules (List(D), Parens(D)). Port of
// MatcherFactory::CreateMatcher(rule_name, parameters).
func (f *factory) createMatcher(ruleName string, params []matcher) (matcher, error) {
	isFunctionCall := len(params) > 0
	if !isFunctionCall {
		if m, ok := f.matchers[ruleName]; ok {
			return m, nil
		}
	}
	rule := f.grammar.Rule(ruleName)
	if rule == nil {
		return nil, fmt.Errorf("failed to create matcher for rule %s - rule is missing", ruleName)
	}
	// matchers can be recursive: cache before recursively constructing
	// (upstream registers every rule's list matcher up front)
	root := f.newList()
	if !isFunctionCall {
		f.matchers[rule.Name] = root
	}
	if len(rule.Parameters) > 1 {
		return nil, fmt.Errorf("only functions with a single parameter are supported")
	}
	if len(params) != len(rule.Parameters) {
		return nil, fmt.Errorf("parameter count mismatch (rule %s expected %d parameters but got %d)",
			ruleName, len(rule.Parameters), len(params))
	}
	body, err := f.createExpression(ruleName, rule.Expression, rule.Parameters, params)
	if err != nil {
		return nil, err
	}
	// a sequence body becomes the rule's own list; anything else is its
	// single element
	if rule.Expression.Type == grammar.ExprSequence {
		root.children = body.(*listMatcher).children
	} else {
		root.children = []matcher{body}
	}

	root.setRule(rule.Name)
	if f.memoized[ruleName] {
		root.memoized = true
	}
	return root, nil
}

// createExpression builds the matcher for one expression node. Port of
// MatcherFactory::CreateMatcher(expression, parameter_map, parameters).
func (f *factory) createExpression(ruleName string, expr *grammar.Expression, paramMap map[string]int, params []matcher) (matcher, error) {
	switch expr.Type {
	case grammar.ExprLiteral:
		return f.keyword(expr.Text), nil
	case grammar.ExprReference:
		if idx, ok := paramMap[expr.Text]; ok {
			// refers to a macro parameter - use it directly
			return params[idx], nil
		}
		return f.createMatcher(expr.Text, nil)
	case grammar.ExprFunctionCall:
		if len(expr.Children) != 1 {
			return nil, fmt.Errorf("function call '%s' expected a single argument", expr.Text)
		}
		param, err := f.createExpression(ruleName, expr.Children[0], paramMap, params)
		if err != nil {
			return nil, err
		}
		return f.createMatcher(expr.Text, []matcher{param})
	case grammar.ExprSequence, grammar.ExprChoice:
		children := make([]matcher, 0, len(expr.Children))
		for _, child := range expr.Children {
			m, err := f.createExpression(ruleName, child, paramMap, params)
			if err != nil {
				return nil, err
			}
			children = append(children, m)
		}
		if expr.Type == grammar.ExprSequence {
			return f.newListWith(children), nil
		}
		// upstream compiles an all-keyword choice to a LiteralChoiceMatcher
		// that dispatches on the token's literal id; it picks the same
		// alternative as trying them in order, so the plain choice stands
		// in for it
		return f.newChoice(children), nil
	case grammar.ExprOptional, grammar.ExprRepeat, grammar.ExprOptionalRepeat:
		if len(expr.Children) != 1 {
			return nil, fmt.Errorf("PEG postfix expression expected a single child")
		}
		child, err := f.createExpression(ruleName, expr.Children[0], paramMap, params)
		if err != nil {
			return nil, err
		}
		switch expr.Type {
		case grammar.ExprOptional:
			return f.newOptional(child), nil
		case grammar.ExprRepeat:
			return f.newRepeat(child), nil
		default:
			// '*' is Optional(Repeat(child))
			return f.newOptional(f.newRepeat(child)), nil
		}
	case grammar.ExprRegex:
		return nil, fmt.Errorf("REGEX operator not supported in PEG grammar (found in rule %s)", ruleName)
	default:
		return nil, fmt.Errorf("unrecognized PEG expression type")
	}
}

//===----------------------------------------------------------------------===//
// Generated tables (transcribed from matcher_factory.cpp and
// compiled_grammar.cpp)
//===----------------------------------------------------------------------===//

// packratMemoizedRules is upstream's designated hot-rule list
// (START/END GENERATED PACKRAT MEMOIZED RULES).
var packratMemoizedRules = []string{
	"Expression",
	"TableRef",
	"ParensTableRef",
	"Identifier",
	"ColId",
	"CatalogQualification",
	"SchemaQualification",
	"ReservedSchemaQualification",
}

// installOverrides transcribes upstream's rule override table
// (START/END GENERATED RULE OVERRIDES + the EndOfInput override). Special
// tokens are handled natively rather than by grammar expansion.
func (f *factory) installOverrides() {
	ident := func(class identifierClass, supportsString bool, display string) matcher {
		return &identifierMatcher{class: class, supportsStringLiteral: supportsString, display: display}
	}
	reserved := func(supportsString bool, display string) matcher {
		return &identifierMatcher{reserved: true, supportsStringLiteral: supportsString, display: display}
	}

	f.addRuleOverride("Identifier", ident(classColumnName, false, "VARIABLE"))
	f.addRuleOverride("ReservedIdentifier", reserved(false, "VARIABLE"))
	f.addRuleOverride("BareColLabel", ident(classBareLabel, false, "?VARIABLE?"))
	f.addRuleOverride("CatalogName", ident(classColumnName, false, "CATALOG_NAME"))
	f.addRuleOverride("SchemaName", ident(classColumnName, false, "SCHEMA_NAME"))
	f.addRuleOverride("ReservedSchemaName", reserved(false, "SCHEMA_NAME"))
	f.addRuleOverride("TableName", ident(classColumnName, true, "TABLE_NAME"))
	f.addRuleOverride("ReservedTableName", reserved(true, "TABLE_NAME"))
	f.addRuleOverride("ColumnName", ident(classColumnName, false, "COLUMN_NAME"))
	f.addRuleOverride("ReservedColumnName", reserved(false, "COLUMN_NAME"))
	f.addRuleOverride("IndexName", ident(classColumnName, false, "VARIABLE"))
	f.addRuleOverride("ReservedIndexName", reserved(false, "VARIABLE"))
	f.addRuleOverride("SequenceName", ident(classColumnName, false, "VARIABLE"))
	f.addRuleOverride("FunctionName", ident(classTypeFunc, false, "SCALAR_FUNCTION_NAME"))
	f.addRuleOverride("ReservedFunctionName", reserved(false, "SCALAR_FUNCTION_NAME"))
	f.addRuleOverride("ReservedKeyword", reserved(false, "VARIABLE"))
	f.addRuleOverride("TableFunctionName", ident(classTypeFunc, false, "TABLE_FUNCTION_NAME"))
	f.addRuleOverride("ReservedTableFunctionName", reserved(false, "TABLE_FUNCTION_NAME"))
	f.addRuleOverride("TypeName", ident(classTypeName, false, "TYPE_NAME"))
	f.addRuleOverride("ReservedTypeName", reserved(false, "TYPE_NAME"))
	f.addRuleOverride("PragmaName", ident(classColumnName, false, "PRAGMA_NAME"))
	f.addRuleOverride("SettingName", ident(classColumnName, false, "SETTING_NAME"))
	f.addRuleOverride("CopyOptionName", reserved(false, "VARIABLE"))
	f.addRuleOverride("NumberLiteral", &numberLiteralMatcher{matcherMeta: matcherMeta{name: "NumberLiteral"}})
	f.addRuleOverride("DottedName", &dottedNameMatcher{matcherMeta: matcherMeta{name: "DottedName"}})
	f.addRuleOverride("StringLiteral", &stringLiteralMatcher{matcherMeta: matcherMeta{name: "StringLiteral"}})
	f.addRuleOverride("OperatorLiteral", &operatorMatcher{})
	f.addRuleOverride("AnyOperatorLiteral", &operatorMatcher{allOperators: true})

	// EndOfInput has no grammar body; satisfied here, as upstream does
	// outside the regenerated block
	f.addRuleOverride("EndOfInput", &endOfInputMatcher{})
}

// OverrideRuleNames returns the names of all rule overrides, for tests that
// cross-check the override table against the vendored grammar.
func OverrideRuleNames() []string {
	return []string{
		"Identifier", "ReservedIdentifier", "BareColLabel", "CatalogName", "SchemaName",
		"ReservedSchemaName", "TableName", "ReservedTableName", "ColumnName",
		"ReservedColumnName", "IndexName", "ReservedIndexName", "SequenceName",
		"FunctionName", "ReservedFunctionName", "ReservedKeyword",
		"TableFunctionName", "ReservedTableFunctionName", "TypeName", "ReservedTypeName", "PragmaName",
		"SettingName", "CopyOptionName", "NumberLiteral", "DottedName", "StringLiteral",
		"OperatorLiteral", "AnyOperatorLiteral", "EndOfInput",
	}
}
