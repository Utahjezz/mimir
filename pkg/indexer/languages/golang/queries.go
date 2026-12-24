package golang

// Queries contains tree-sitter query patterns for Go symbol extraction.
// Covers:

// CallQueries contains tree-sitter query patterns for Go call-site extraction.
// Matches:
//   - plain function calls: foo()
//   - method/selector calls: obj.Method() or pkg.Func()
//   - generic calls with one argument: f[int](x), which the grammar cannot
//     tell apart from a type conversion
//
// Each match yields a @callee capture whose text is the function/method name.
const CallQueries = `
(call_expression
  function: (identifier) @callee) @call

(call_expression
  function: (selector_expression
    operand: (_) @operand
    field: (field_identifier) @callee)) @call

(type_conversion_expression
  type: (generic_type
    type: [
      (type_identifier) @callee
      (qualified_type
        package: (package_identifier) @operand
        name: (type_identifier) @callee)
    ])) @call
`

// Queries contains tree-sitter query patterns for Go symbol extraction.
// Covers:
//   - function declarations (func Foo)
//   - method declarations (func (r *T) Foo), with T as the parent
//   - struct type declarations (type Foo struct)
//   - interface type declarations (type Foo interface)
//   - other type declarations / named types (type Foo Bar)
//   - true type aliases with = (type Foo = Bar)
//   - iota const blocks — idiomatic Go enums (captures the first const name)
//   - package-level var declarations (single and block) — anchored to source_file
const Queries = `
(function_declaration
  name: (identifier) @name) @function

(method_declaration
  receiver: (parameter_list
    (parameter_declaration
      type: (_) @receiver))
  name: (field_identifier) @name) @method

(type_spec
  name: (type_identifier) @name
  type: (struct_type)) @class

(type_spec
  name: (type_identifier) @name
  type: (interface_type)) @interface

(type_spec
  name: (type_identifier) @name
  type: [
    (type_identifier)
    (qualified_type)
    (pointer_type)
    (slice_type)
    (array_type)
    (map_type)
    (channel_type)
    (function_type)
  ]) @type

(type_alias
  name: (type_identifier) @name) @type

(const_declaration
  (const_spec
    name: (identifier) @name
    value: (expression_list (iota)))) @enum

(source_file
  (var_declaration
    (var_spec
      name: (identifier) @name)) @variable)

(source_file
  (var_declaration
    (var_spec_list
      (var_spec
        name: (identifier) @name))) @variable)
`

// ImportQueries contains tree-sitter query patterns for Go import extraction.
// Matches import_spec nodes inside import declarations:
//   - plain import:   import "fmt"                 → path="fmt", alias=""
//   - aliased import: import myfmt "fmt"            → path="fmt", alias="myfmt"
//   - dot import:     import . "fmt"                → path="fmt", alias="."
//   - blank import:   import _ "fmt"                → path="fmt", alias="_"
//
// Each match yields a @path capture (the string literal content) and an
// optional @alias capture (package_identifier, blank_identifier, or dot).
const ImportQueries = `
(import_spec
  (interpreted_string_literal
    (interpreted_string_literal_content) @path)) @import

(import_spec
  (package_identifier) @alias
  (interpreted_string_literal
    (interpreted_string_literal_content) @path)) @import

(import_spec
  (blank_identifier) @alias
  (interpreted_string_literal
    (interpreted_string_literal_content) @path)) @import

(import_spec
  (dot) @alias
  (interpreted_string_literal
    (interpreted_string_literal_content) @path)) @import
`

// RefQueries captures functions used as values rather than called:
//   - composite literals: RunE: runIndex / []func(){a, b}
//   - declarations and assignments: f := myFunc / h.sync = h.syncOne
//   - arguments and results: register(myFunc) / return myFunc
//
// These are combined with CallQueries in ExtractCalls so that such functions
// are recorded as "used". The same positions mostly hold plain variables, so
// runRefQuery drops a @value that is @local to the enclosing declaration, and
// a selector @method_value that does not name an @own_method of the file. The
// @operand and @type captures let goScope work out what a call refers to.
const RefQueries = `
(keyed_element (literal_element) (literal_element (identifier) @value))
(literal_value (literal_element (identifier) @value))
(var_spec value: (expression_list (identifier) @value))
(short_var_declaration right: (expression_list (identifier) @value))
(assignment_statement right: (expression_list (identifier) @value))
(argument_list (identifier) @value)
(return_statement (expression_list (identifier) @value))

(keyed_element (literal_element) (literal_element (selector_expression operand: (_) @operand field: (field_identifier) @method_value)))
(literal_value (literal_element (selector_expression operand: (_) @operand field: (field_identifier) @method_value)))
(var_spec value: (expression_list (selector_expression operand: (_) @operand field: (field_identifier) @method_value)))
(short_var_declaration right: (expression_list (selector_expression operand: (_) @operand field: (field_identifier) @method_value)))
(assignment_statement right: (expression_list (selector_expression operand: (_) @operand field: (field_identifier) @method_value)))
(argument_list (selector_expression operand: (_) @operand field: (field_identifier) @method_value))
(return_statement (expression_list (selector_expression operand: (_) @operand field: (field_identifier) @method_value)))

(method_declaration name: (field_identifier) @own_method)

(parameter_declaration name: (identifier) @local type: (_) @type)
(variadic_parameter_declaration name: (identifier) @local)
(short_var_declaration left: (expression_list (identifier) @local))
(short_var_declaration
  left: (expression_list . (identifier) @local .)
  right: (expression_list . [
    (composite_literal type: (_) @type)
    (unary_expression operand: (composite_literal type: (_) @type))
  ] .))
(range_clause left: (expression_list (identifier) @local))
(receive_statement left: (expression_list (identifier) @local))
(type_switch_statement alias: (expression_list (identifier) @local))
(block (var_declaration (var_spec name: (identifier) @local type: (_)? @type)))
(block (var_declaration (var_spec_list (var_spec name: (identifier) @local type: (_)? @type))))
(block (const_declaration (const_spec name: (identifier) @local)))
`
