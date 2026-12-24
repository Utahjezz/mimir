package typescript

// CallQueries captures direct function and method call sites in TypeScript/TSX.
// Matches:
//   - plain calls: foo()
//   - method/selector calls: obj.method()
const CallQueries = `
(call_expression
  function: (identifier) @callee) @call

(call_expression
  function: (member_expression
    object: (_) @operand
    property: (property_identifier) @callee)) @call
`

// TSXCallQueries extends CallQueries with JSX element patterns for TSX files.
// Matches everything CallQueries matches, plus:
//   - JSX opening elements: <MyComponent prop={x}>
//   - JSX self-closing elements: <MyComponent />
//
// Note: lowercase-initial JSX identifiers (native HTML tags such as <div>,
// <span>, <input>) are filtered out at runtime in runCallQuery so that only
// user-defined component names (PascalCase / uppercase-initial) are recorded
// as call references.
//
// These patterns are intentionally separated from CallQueries because
// jsx_opening_element and jsx_self_closing_element are only valid node types
// in the TSX grammar — compiling them against the plain TypeScript grammar
// will produce a query compilation error.
const TSXCallQueries = CallQueries + `
(jsx_opening_element
  name: (identifier) @callee) @call

(jsx_self_closing_element
  name: (identifier) @callee) @call
`

// ImportQueries contains tree-sitter query patterns for TypeScript import extraction.
// Matches import_statement nodes:
//   - side-effect import:    import 'mod'              → path="mod", alias=""
//   - default import:        import X from 'mod'       → path="mod", alias=""
//   - named imports:         import { A, B } from 'mod'→ path="mod", alias=""
//   - namespace import:      import * as ns from 'mod' → path="mod", alias=""
//
// Each match yields only a @path capture (the string_fragment of the module specifier).
// Aliases (the locally-bound name) are not captured; alias is always "".
// To add alias support, extend this query with @alias captures per import form.
const ImportQueries = `
(import_statement
  source: (string
    (string_fragment) @path)) @import
`

// Queries contains tree-sitter query patterns for TypeScript symbol extraction.
// Covers all JS patterns plus TypeScript-specific constructs:
// interfaces, type aliases, enums (regular and const), namespaces,
// abstract classes, abstract methods, decorated classes,
// and generator functions (function* foo).
const Queries = `
(function_declaration
  name: (identifier) @name) @function

(generator_function_declaration
  name: (identifier) @name) @function

(lexical_declaration
  (variable_declarator
    name: (identifier) @name
    value: [(arrow_function) (function_expression)])) @function

(variable_declaration
  (variable_declarator
    name: (identifier) @name
    value: [(arrow_function) (function_expression)])) @function

(class_declaration
  name: (type_identifier) @name) @class

(abstract_class_declaration
  name: (type_identifier) @name) @class

(method_definition
  name: (property_identifier) @name) @method

(abstract_method_signature
  name: (property_identifier) @name) @method

(expression_statement
  (assignment_expression
    left: (member_expression
      property: (property_identifier) @name)
    right: [(function_expression) (arrow_function)])) @function

(interface_declaration
  name: (type_identifier) @name) @interface

(type_alias_declaration
  name: (type_identifier) @name) @type

(enum_declaration
  name: (identifier) @name) @enum

(internal_module
  name: (identifier) @name) @namespace

(variable_declarator
  name: (identifier) @name
  value: (call_expression
    function: [
      (identifier) @_wrapper
      (member_expression property: (property_identifier) @_wrapper)
    ])
  (#match? @_wrapper "^(memo|forwardRef|useCallback)$")) @function

(public_field_definition
  name: (property_identifier) @name
  value: [(arrow_function) (function_expression)]) @method

(variable_declarator
  name: (identifier) @name
  value: (as_expression
    (call_expression
      function: [
        (identifier) @_wrapper
        (member_expression property: (property_identifier) @_wrapper)
      ]))
  (#match? @_wrapper "^(memo|forwardRef|useCallback)$")) @function
`
