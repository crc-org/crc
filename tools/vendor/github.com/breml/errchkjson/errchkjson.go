// Package errchkjson defines an Analyzer that finds places, where it is
// safe to omit checking the error returned from json.Marshal.
package errchkjson

import (
	"cmp"
	"flag"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"
)

type errchkjson struct {
	omitSafe         bool // -omit-safe flag
	reportNoExported bool // -report-no-exported flag
}

// NewAnalyzer returns a new errchkjson analyzer.
func NewAnalyzer() *analysis.Analyzer {
	errchkjson := &errchkjson{}

	a := &analysis.Analyzer{
		Name: "errchkjson",
		Doc:  "Checks types passed to the json encoding functions. Reports unsupported types and reports occurrences where the check for the returned error can be omitted.",
		Run:  errchkjson.run,
	}

	a.Flags.Init("errchkjson", flag.ExitOnError)
	a.Flags.BoolVar(&errchkjson.omitSafe, "omit-safe", false, "if omit-safe is true, checking of safe returns is omitted")
	a.Flags.BoolVar(&errchkjson.reportNoExported, "report-no-exported", false, "if report-no-exported is true, encoding a struct without exported fields is reported as issue")
	a.Flags.Var(versionFlag{}, "V", "print version and exit")

	return a
}

func (e *errchkjson) run(pass *analysis.Pass) (interface{}, error) {
	for _, file := range pass.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			return e.inspect(pass, n)
		})
	}

	return nil, nil
}

func (e *errchkjson) inspect(pass *analysis.Pass, n ast.Node) bool {
	switch n := n.(type) {
	case *ast.ReturnStmt:
		// if the error is returned, it is the caller's responsibility to check
		// the return value. The call itself is therefore not checked, but
		// function literals and nested calls are.
		for _, result := range n.Results {
			if ce, _, _, ok := jsonFuncCall(pass, result); ok {
				e.inspectCall(pass, ce)
				continue
			}
			e.inspectExprs(pass, result)
		}
		return false

	case *ast.ExprStmt:
		return !e.inspectJSONCall(pass, n.X, blankIdentifier)

	case *ast.DeferStmt:
		return !e.inspectJSONCall(pass, n.Call, blankIdentifier)

	case *ast.GoStmt:
		return !e.inspectJSONCall(pass, n.Call, blankIdentifier)

	case *ast.CallExpr:
		// A JSON call in any other position than a statement or an
		// assignment (e.g. a function argument, a comparison, a switch tag
		// or an element of a composite literal) uses the returned error.
		return !e.inspectJSONCall(pass, n, errorUsed)

	case *ast.AssignStmt:
		return e.inspectAssignment(pass, n.Lhs, n.Rhs, false)

	case *ast.ValueSpec:
		lhs := make([]ast.Expr, 0, len(n.Names))
		for _, name := range n.Names {
			lhs = append(lhs, name)
		}
		return e.inspectAssignment(pass, lhs, n.Values, true)
	}

	return true
}

// inspectAssignment handles the assignment of the values rhs to lhs, either
// by an assignment statement or by a var declaration (valueSpec is true). It
// returns false, if the children of the assignment must not be inspected.
func (e *errchkjson) inspectAssignment(pass *analysis.Pass, lhs []ast.Expr, rhs []ast.Expr, valueSpec bool) bool {
	if len(rhs) == 1 {
		_, _, jf, ok := jsonFuncCall(pass, rhs[0])
		if !ok || len(lhs) <= jf.errIdx {
			return true
		}
		errorTarget := evaluateMarshalErrorTarget(lhs[jf.errIdx])
		// For backwards compatibility, var declarations of
		// encoding/json.Marshal and encoding/json.MarshalIndent are not
		// reported, if the error is checked but the argument is safe, because
		// this would add new findings.
		if valueSpec && !jf.v2 && !jf.alwaysOmitSafe && errorTarget == variableAssignment {
			errorTarget = errorUsed
		}
		e.inspectJSONCall(pass, rhs[0], errorTarget)
		e.inspectExprs(pass, lhs...)
		return false
	}

	if len(lhs) != len(rhs) {
		return true
	}

	// Multi-value assignment (e.g. `n, err := 0, json.MarshalWrite(w, v)`),
	// only functions returning a single value (the error) are possible.
	for i, expr := range rhs {
		_, _, jf, ok := jsonFuncCall(pass, expr)
		if ok && jf.errIdx == 0 {
			e.inspectJSONCall(pass, expr, evaluateMarshalErrorTarget(lhs[i]))
			continue
		}
		e.inspectExprs(pass, expr)
	}
	e.inspectExprs(pass, lhs...)
	return false
}

// inspectJSONCall checks expr, if it is a call of one of the JSON encoding
// functions, and inspects the operands of the call. It returns false without
// inspecting anything, if expr is not such a call.
func (e *errchkjson) inspectJSONCall(pass *analysis.Pass, expr ast.Expr, errorTarget marshalErrorTarget) bool {
	ce, fnName, jf, ok := jsonFuncCall(pass, expr)
	if !ok {
		return false
	}
	e.handleJSONMarshal(pass, ce, fnName, jf, errorTarget)
	e.inspectCall(pass, ce)
	return true
}

// inspectCall inspects the called function (including the receiver of a
// method) and the arguments of the call ce, but not the call itself.
func (e *errchkjson) inspectCall(pass *analysis.Pass, ce *ast.CallExpr) {
	e.inspectExprs(pass, ce.Fun)
	e.inspectExprs(pass, ce.Args...)
}

// inspectExprs inspects the given expressions. Function literals are inspected
// like any other code.
func (e *errchkjson) inspectExprs(pass *analysis.Pass, exprs ...ast.Expr) {
	for _, expr := range exprs {
		ast.Inspect(expr, func(n ast.Node) bool {
			return e.inspect(pass, n)
		})
	}
}

// jsonFuncCall reports, if expr is a call of one of the JSON encoding
// functions checked by errchkjson. Parentheses and type conversions (e.g.
// `error(enc.Encode(v))`) around the call are ignored.
func jsonFuncCall(pass *analysis.Pass, expr ast.Expr) (*ast.CallExpr, string, jsonFunc, bool) {
	ce, ok := ast.Unparen(expr).(*ast.CallExpr)
	for ok && len(ce.Args) == 1 && pass.TypesInfo.Types[ce.Fun].IsType() {
		ce, ok = ast.Unparen(ce.Args[0]).(*ast.CallExpr)
	}
	if !ok {
		return nil, "", jsonFunc{}, false
	}
	fn, _ := typeutil.Callee(pass.TypesInfo, ce).(*types.Func)
	if fn == nil {
		return nil, "", jsonFunc{}, false
	}
	jf, ok := jsonFuncs[fn.FullName()]
	if sel, isSel := ast.Unparen(ce.Fun).(*ast.SelectorExpr); ok && isSel {
		if selection := pass.TypesInfo.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
			// The first argument of a method expression (e.g.
			// `(*json.Encoder).Encode(enc, v)`) is the receiver.
			jf.argIdx++
			jf.methodExpr = true
		}
	}
	return ce, fn.FullName(), jf, ok
}

func evaluateMarshalErrorTarget(n ast.Expr) marshalErrorTarget {
	if errIdent, ok := n.(*ast.Ident); ok {
		if errIdent.Name == "_" {
			return blankIdentifier
		}
	}
	return variableAssignment
}

type marshalErrorTarget int

const (
	blankIdentifier    = iota // the returned error from the JSON marshal function is assigned to the blank identifier "_".
	variableAssignment        // the returned error from the JSON marshal function is assigned to a variable.
	errorUsed                 // the returned error from the JSON marshal function is used in any other way (e.g. passed to an other function as argument, compared or stored).
)

// jsonFunc describes a JSON encoding function, which is checked by errchkjson.
type jsonFunc struct {
	argIdx         int  // index of the argument, which is encoded to JSON.
	errIdx         int  // index of the error in the returned values.
	alwaysOmitSafe bool // the function may return errors not related to the encoded type (e.g. from an io.Writer).
	v2             bool // the function is part of encoding/json/v2.
	encoderOpts    bool // the encoding is affected by the options of the passed jsontext.Encoder.
	methodExpr     bool // the function is called by a method expression, the first argument is the receiver.
}

var jsonFuncs = map[string]jsonFunc{
	"encoding/json.Marshal":           {argIdx: 0, errIdx: 1},
	"encoding/json.MarshalIndent":     {argIdx: 0, errIdx: 1},
	"(*encoding/json.Encoder).Encode": {argIdx: 0, errIdx: 0, alwaysOmitSafe: true},
	"encoding/json/v2.Marshal":        {argIdx: 0, errIdx: 1, v2: true},
	"encoding/json/v2.MarshalWrite":   {argIdx: 1, errIdx: 0, alwaysOmitSafe: true, v2: true},
	"encoding/json/v2.MarshalEncode":  {argIdx: 1, errIdx: 0, alwaysOmitSafe: true, v2: true, encoderOpts: true},
}

func (e *errchkjson) handleJSONMarshal(pass *analysis.Pass, ce *ast.CallExpr, fnName string, jf jsonFunc, errorTarget marshalErrorTarget) {
	argTypes := callArgTypes(pass, ce, jf.v2 || jf.methodExpr)
	if len(argTypes) <= jf.argIdx {
		return
	}

	omitSafe := e.omitSafe || jf.alwaysOmitSafe

	var err error
	var noExported bool
	if jf.v2 && len(argTypes) > jf.argIdx+1 {
		// Options (e.g. json.WithMarshalers) can change the encoding of any type,
		// therefore the safety of the encoding can not be determined.
		err = fmt.Errorf("options passed, safety of the encoding can not be determined")
	} else {
		t := argTypes[jf.argIdx]
		if t == nil {
			// Not sure, if this is at all possible
			if errorTarget == blankIdentifier {
				pass.Reportf(ce.Pos(), "Type of argument to `%s` could not be evaluated and error return value is not checked", fnName)
			}
			return
		}

		isPtr := false
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
			isPtr = true
		}

		err, noExported = e.jsonSafeArg(t, isPtr, jf.v2)
		if jf.v2 && err != nil && safeConstantArgV2(pass, ce, jf, t) {
			err = nil
		}
		if jf.encoderOpts {
			// The options of the encoder (e.g. json.WithMarshalers passed to
			// jsontext.NewEncoder) can change the encoding of any type,
			// therefore a type is never considered unsupported.
			err = demoteUnsupported(err)
		}
	}

	if noExported {
		pass.Reportf(ce.Pos(), "Error argument passed to `%s` does not contain any exported field", fnName)
	}
	if err != nil {
		if isUnsupported(err) {
			pass.Reportf(ce.Pos(), "`%s` for %v", fnName, err)
			return
		}
		// Only care about unsafe types if they are assigned to the blank identifier.
		if errorTarget == blankIdentifier {
			pass.Reportf(ce.Pos(), "Error return value of `%s` is not checked: %v", fnName, err)
		}
	}
	if err == nil && errorTarget == variableAssignment && !omitSafe {
		pass.Reportf(ce.Pos(), "Error return value of `%s` is checked but passed argument is safe", fnName)
	}
	// Report an error, if err for json.Marshal is not checked and safe types are omitted
	if err == nil && errorTarget == blankIdentifier && omitSafe {
		pass.Reportf(ce.Pos(), "Error return value of `%s` is not checked", fnName)
	}
}

const (
	allowedBasicTypes       = types.IsBoolean | types.IsInteger | types.IsString
	allowedMapKeyBasicTypes = types.IsInteger | types.IsString
	unsupportedBasicTypes   = types.IsComplex
)

// safeConstantArgV2 reports, if the argument to be encoded of the call ce is a
// constant of type t, which is always encoded by encoding/json/v2 without
// error, although other values of type t may fail: a string constant with
// valid UTF-8 or a float constant (constants are always finite).
//
// For backwards compatibility, this is not applied to encoding/json, where
// float constants would otherwise be reported as safe.
func safeConstantArgV2(pass *analysis.Pass, ce *ast.CallExpr, jf jsonFunc, t types.Type) bool {
	if len(ce.Args) <= jf.argIdx {
		// Multi-value argument (e.g. json.MarshalWrite(f())).
		return false
	}
	tv, ok := pass.TypesInfo.Types[ce.Args[jf.argIdx]]
	if !ok || tv.Value == nil {
		return false
	}
	// The encoding of types with methods (or of encoding/json.Number) does
	// not only depend on the value.
	if implementsMarshaler(t, true) || t.String() == "encoding/json.Number" {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	switch {
	case b.Info()&types.IsString != 0:
		return tv.Value.Kind() == constant.String && utf8.ValidString(constant.StringVal(tv.Value))
	case b.Info()&types.IsFloat != 0:
		return true
	}
	return false
}

// callArgTypes returns the types of the arguments of the call ce. If
// expandTuple is true and the only argument is a call returning multiple
// values (e.g. json.MarshalWrite(f())), the types of the returned values are
// returned instead.
//
// For encoding/json, multi-value arguments are not expanded for backwards
// compatibility (except for method expressions), the tuple type is checked as
// is (and considered unsafe).
func callArgTypes(pass *analysis.Pass, ce *ast.CallExpr, expandTuple bool) []types.Type {
	if expandTuple && len(ce.Args) == 1 {
		if tuple, ok := pass.TypesInfo.TypeOf(ce.Args[0]).(*types.Tuple); ok {
			argTypes := make([]types.Type, 0, tuple.Len())
			for v := range tuple.Variables() {
				argTypes = append(argTypes, v.Type())
			}
			return argTypes
		}
	}

	argTypes := make([]types.Type, 0, len(ce.Args))
	for _, arg := range ce.Args {
		argTypes = append(argTypes, pass.TypesInfo.TypeOf(arg))
	}
	return argTypes
}

// safeState holds the state of checking the type of a single argument to a
// JSON encoding function.
type safeState struct {
	v2 bool // apply the rules of encoding/json/v2.
	// compat is set for the first pass for encoding/json (see jsonSafeArg).
	// Recursive types, marshaler methods with a pointer receiver, embedded
	// structs of unexported types and the fields promoted from them are not
	// reported. Nevertheless, such a method is still called instead of
	// checking the type and such a field may still hide other fields.
	compat bool

	// versions is the set of versions of encoding/json/v2 (or of
	// encoding/json, see versionsV1), which encode the type currently being
	// checked: a field of a struct is not encoded by all versions (see
	// fieldV1 and fieldV2), a type is therefore not reached by every
	// version the same way.
	versions goVersions
	// inProgress contains the named types and structs, which are currently
	// being checked.
	inProgress map[inProgressKey]bool
	// results contains the results of the named types and structs, which
	// have been checked already.
	results map[safeResultKey]error
}

// inProgressKey identifies a named type or a struct, which is currently being
// checked.
type inProgressKey struct {
	t types.Type
	// addr is set, if the value can be addressed and safeState.compat is set.
	// Otherwise, reaching a type again is an error, independent of whether the
	// value can be addressed.
	addr bool
}

// safeResultKey identifies the result of checking a named type or a struct,
// which is encoded by the given versions of encoding/json or
// encoding/json/v2.
type safeResultKey struct {
	t        types.Type
	versions goVersions
	// addr is set, if the value can be addressed. encoding/json calls
	// marshaler methods declared on *T only for such values. For
	// encoding/json/v2, addr is always false.
	addr bool
}

func newSafeState(v2 bool) *safeState {
	st := &safeState{
		v2:         v2,
		inProgress: map[inProgressKey]bool{},
		results:    map[safeResultKey]error{},
		versions:   allVersionsV1,
	}
	if v2 {
		st.versions = allVersions
	}
	return st
}

// jsonSafeArg checks, if encoding an argument of type t (or a pointer to it, if
// addr is true) to JSON can fail, see jsonSafe for the returned error.
// noExported is true, if t is a struct without exported fields and the
// report-no-exported flag is set.
//
// For encoding/json, only the first unsafe or unsupported field of a struct is
// reported. Recursive types, marshaler methods with a pointer receiver,
// embedded structs of unexported types with a JSON name and fields promoted
// from embedded structs of unexported types have not been reported in the past.
// For backwards compatibility, they must not prevent findings for later fields.
// Therefore, they are only reported by a second pass, if the type is safe
// otherwise. An embedded struct of an unexported type with an error in its
// struct tag is an exception, it is considered by both passes. If the first pass only finds a
// type, which is unsupported by some versions of encoding/json, the second
// pass may still find a type, which is unsupported by all versions.
func (e *errchkjson) jsonSafeArg(t types.Type, addr bool, v2 bool) (err error, noExported bool) {
	st := newSafeState(v2)
	st.compat = !v2
	err = e.jsonSafe(t, 0, addr, st)
	_, noExported = err.(noexported)
	if !v2 && (err == nil || noExported || isDemoted(err)) {
		fullErr := e.jsonSafe(t, 0, addr, newSafeState(v2))
		if isUnsupported(fullErr) || (fullErr != nil && !isDemoted(err)) {
			err = fullErr
		}
	}
	return err, noExported
}

// jsonSafe checks, if encoding a value of type t to JSON can fail. If
// st.v2 is true, the rules of encoding/json/v2 are applied. The addr parameter
// indicates whether the value being checked can be addressed.
//
// The returned error is nil (safe), an unsupported error (the type or a type it
// contains can not be encoded by any of the versions in st.versions) or any
// other error (unsafe, encoding may fail). An unsupported type is reported, even
// if encoding succeeds for some values (e.g. nil or empty ones). With st.compat,
// nil does not mean that the type is safe, because not everything is reported
// (see safeState).
func (e *errchkjson) jsonSafe(t types.Type, level int, addr bool, st *safeState) (err error) {
	// encoding/json/v2 always calls marshaler methods with a pointer receiver,
	// the addressability of a value is therefore only relevant for
	// encoding/json.
	addr = addr && !st.v2
	// With st.compat, a type in progress is skipped when it is reached again.
	// This is only valid, if its addressability is the same, because it
	// determines, which marshaler methods are called instead of checking the
	// fields.
	progressKey := inProgressKey{t: t, addr: addr && st.compat}
	if st.inProgress[progressKey] {
		// A type, which is currently being checked, is recursive (e.g.
		// `type Node struct{ Next *Node }` or `type Tree map[string]Tree`).
		// Encoding fails for cyclic values and for values exceeding the
		// maximum nesting depth. For encoding/json not based on
		// encoding/json/v2, the latter only applies to indented output (see
		// https://github.com/breml/errchkjson/issues/94).
		if st.compat {
			return nil
		}
		return fmt.Errorf("unsafe recursive type `%s` found", t.String())
	}
	resultKey := safeResultKey{t: t, versions: st.versions, addr: addr}
	if res, ok := st.results[resultKey]; ok {
		return res
	}
	// Named types may be recursive without a struct being involved (e.g.
	// `type Tree map[string]Tree`), they are therefore tracked as well.
	_, isNamed := types.Unalias(t).(*types.Named)
	_, isStruct := t.Underlying().(*types.Struct)
	if isNamed || isStruct {
		st.inProgress[progressKey] = true
		defer func() {
			delete(st.inProgress, progressKey)
			// A type is checked only once (for the same versions),
			// otherwise the check takes exponential time for types
			// referencing each other.
			//
			// The result of a type, which is part of a cycle, does not
			// cover the types, which were in progress and have been reached
			// again (recursion). It is reused nevertheless, because this
			// does not affect the result for the checked argument: the
			// types in progress are checked completely on their own and are
			// encoded by the same versions, and a recursive type is never
			// safe for encoding/json/v2. For encoding/json, the check stops
			// at the first error, unless it is an unsupported type, which is
			// only encoded by some versions (see jsonSafeStruct). In the first pass, the types in progress
			// are checked separately for values, which can be addressed, and
			// values, which can not. In the second pass, a recursive type is
			// never safe (see jsonSafeArg).
			st.results[resultKey] = err
		}()
	}

	// encoding/json/v2 always calls marshaler methods with a pointer receiver,
	// even if the value is not addressable.
	if implementsMarshaler(t, st.v2) {
		return fmt.Errorf("unsafe type `%s` found", t.String())
	}
	// encoding/json calls them only for addressable values (see
	// https://github.com/breml/errchkjson/issues/92).
	if addr && implementsMarshaler(t, true) {
		if st.compat {
			return nil
		}
		return fmt.Errorf("unsafe type `%s` found", t.String())
	}

	// In encoding/json/v2, time.Duration has no default representation and
	// encoding it fails for all values.
	if st.v2 && isTimeDuration(t) {
		return newUnsupportedError(fmt.Errorf("unsupported type `%s` found", t.String()))
	}

	switch ut := t.Underlying().(type) {
	case *types.Basic:
		if ut.Info()&allowedBasicTypes > 0 { // bool, int-family, string
			if ut.Info()&types.IsString > 0 {
				if t.String() == "encoding/json.Number" {
					return fmt.Errorf("unsafe type `%s` found", t.String())
				}
				// encoding/json/v2 rejects strings containing invalid UTF-8.
				if st.v2 {
					return fmt.Errorf("unsafe type `%s` found", t.String())
				}
			}
			return nil
		}
		if ut.Info()&unsupportedBasicTypes > 0 { // complex64, complex128
			return newUnsupportedError(fmt.Errorf("unsupported type `%s` found", ut.String()))
		}
		switch ut.Kind() {
		case types.UntypedNil:
			return nil
		case types.UnsafePointer:
			return newUnsupportedError(fmt.Errorf("unsupported type `%s` found", ut.String()))
		default:
			// E.g. float32, float64
			return fmt.Errorf("unsafe type `%s` found", ut.String())
		}

	case *types.Array:
		if ut.Len() == 0 {
			// Arrays of length 0 are encoded without considering the
			// element type.
			return nil
		}
		// The elements of an array can be addressed if the array can be.
		return e.jsonSafe(ut.Elem(), level+1, addr, st)

	case *types.Slice:
		// nil and empty slices are encoded without considering the element
		// type. Nevertheless, an unsupported element type is reported as
		// unsupported, because such a slice is expected to contain elements
		// at some point, which then fails at runtime. The elements of a
		// slice can always be addressed.
		return e.jsonSafe(ut.Elem(), level+1, true, st)

	case *types.Struct:
		if st.v2 {
			return e.jsonSafeStructV2(t, ut, level, st)
		}
		return e.jsonSafeStruct(t, ut, level, addr, st)

	case *types.Pointer:
		// A nil pointer is encoded as null. As for slices, an unsupported
		// type behind a pointer is reported as unsupported nevertheless.
		// The pointed to value can be addressed.
		return e.jsonSafe(ut.Elem(), level+1, true, st)

	case *types.Map:
		// nil and empty maps are encoded without considering the key type
		// (as of Go 1.27 for encoding/json) and the element type. As for
		// slices, unsupported key or element types are reported as
		// unsupported nevertheless. Map keys and values can not be
		// addressed.
		return combineErrors(jsonSafeMapKey(ut.Key(), st.v2), e.jsonSafe(ut.Elem(), level+1, false, st))

	case *types.Chan, *types.Signature:
		// Types that are not supported for encoding to json:
		return newUnsupportedError(fmt.Errorf("unsupported type `%s` found", ut.String()))

	default:
		// Types that are not supported for encoding to json or are not completely safe, like: interfaces
		return fmt.Errorf("unsafe type `%s` found", t.String())
	}
}

// jsonSafeStruct checks the struct ut (the underlying type of t) according to
// the rules of encoding/json. For backwards compatibility, the check stops at
// the first unsafe or unsupported field.
//
// A field is not encoded by all versions of encoding/json (see versionsV1). The
// encoding of the struct only always fails (unsupported), if it fails for every
// version. An unsupported type, which is only encoded by some versions, is
// therefore unsafe and does not stop the check, because a later field may still
// be unsupported for the other versions.
func (e *errchkjson) jsonSafeStruct(t types.Type, ut *types.Struct, level int, addr bool, st *safeState) error {
	var partial error          // first unsupported type, which is only encoded by some versions.
	var firstUnsupported error // first unsupported field.
	var rejected goVersions    // versions, for which the encoding always fails.
	for _, f := range collectFieldsV1(t, ut) {
		if st.compat && f.unexported {
			continue
		}
		var err error
		encodedBy := f.encodedBy & st.versions
		if encodedBy != 0 {
			// The zero value of a field with the `omitzero` option is
			// omitted without encoding it (as of Go 1.24) and fields
			// promoted from a nil embedded pointer are skipped.
			// Nevertheless, an unsupported type is reported as
			// unsupported (see the handling of slices).
			outerVersions := st.versions
			st.versions = encodedBy
			err = e.jsonSafe(f.field.Type(), level+1, addr || f.viaPtr, st)
			st.versions = outerVersions
		}
		if isUnsupported(err) {
			if firstUnsupported == nil {
				firstUnsupported = err
			}
			rejected |= encodedBy
			if rejected == st.versions {
				return firstUnsupported
			}
			err = demoteUnsupported(err)
		} else if f.tagErr != nil {
			err = f.tagErr
		}
		switch {
		case err == nil || partial != nil:
			// Only a field, which is unsupported, takes precedence over
			// a type, which is unsupported by some versions.
		case isDemoted(err):
			partial = err
		default:
			return err
		}
	}
	if partial != nil {
		return partial
	}
	if st.compat && e.reportNoExported && level == 0 {
		for i := range ut.NumFields() {
			if ut.Field(i).Exported() && !ignoredField(ut, i) {
				return nil
			}
		}
		return newNoexportedError(fmt.Errorf("struct does not export any field"))
	}
	return nil
}

// ignoredField reports, if the i-th field of the struct ut is omitted in
// JSON (`json:"-"`).
func ignoredField(ut *types.Struct, i int) bool {
	return reflect.StructTag(ut.Tag(i)).Get("json") == "-"
}

// fieldV1 is a field of a struct, which is considered for encoding by
// encoding/json.
type fieldV1 struct {
	field   *types.Var
	path    []int // index path of the field, starting at the checked struct.
	name    string
	hasName bool // the JSON object name is given in the json struct tag.
	viaPtr  bool // the field is promoted from an embedded pointer and can therefore be addressed.
	// unexported is set for embedded structs of unexported types and the
	// fields promoted from them. An embedded struct with an error in its
	// struct tag is an exception, it is considered by both passes (see
	// jsonSafeArg).
	unexported bool
	// embedded is set, if the fields of the struct are promoted instead of
	// encoding the field itself.
	embedded bool
	// fallback is set, if the entries of the map (or the jsontext.Value) are
	// encoded as additional JSON object members.
	fallback bool
	// encodedBy is the set of versions of encoding/json, which encode the
	// field. A version does not encode a field, which is ignored, embedded or
	// hidden by an other field.
	encodedBy goVersions
	tagErr    error // error in the struct tag, reported even if the field is hidden.
}

// collectFieldsV1 collects the fields of the struct ut (the underlying type of
// t) like the versions of encoding/json do and returns them in the order of
// their definition. A field is only returned once, with all the versions, which
// encode it.
func collectFieldsV1(t types.Type, ut *types.Struct) []fieldV1 {
	var fields []fieldV1
	for _, version := range versionsV1 {
		for _, f := range collectVersionFieldsV1(t, ut, version) {
			i, found := slices.BinarySearchFunc(fields, f.path, func(f fieldV1, path []int) int {
				return slices.Compare(f.path, path)
			})
			if found {
				fields[i].encodedBy |= f.encodedBy
				continue
			}
			fields = slices.Insert(fields, i, f)
		}
	}
	return fields
}

// collectVersionFieldsV1 collects the fields of the struct ut (the underlying
// type of t) like the given version of encoding/json does.
//
// The fields of embedded structs are promoted, the embedded structs themselves
// are not encoded and their marshaler methods are not called. As for
// encoding/json/v2 (see collectFieldsV2), the fields are collected with a
// breadth-first search and an embedded struct, which has been visited already,
// is not visited again.
func collectVersionFieldsV1(t types.Type, ut *types.Struct, version goVersions) []fieldV1 {
	type embeddedV1 struct {
		ut            *types.Struct
		path          []int
		viaPtr        bool
		unexported    bool
		visitChildren bool
	}

	var fields, fallbacks []fieldV1
	queue := []embeddedV1{{ut: ut, visitChildren: true}}
	var seen typeutil.Map
	seen.Set(t, true)
	for qi := 0; qi < len(queue); qi++ {
		qe := queue[qi]
		for i := range qe.ut.NumFields() {
			f := newFieldV1(qe.ut, i, version)
			if f == nil {
				continue
			}
			f.path = append(slices.Clip(qe.path), i)
			f.viaPtr = qe.viaPtr
			f.unexported = f.unexported || qe.unexported

			switch {
			case f.embedded:
				tf := indirectType(f.field.Type())
				if qe.visitChildren {
					queue = append(queue, embeddedV1{
						ut:            tf.Underlying().(*types.Struct),
						path:          f.path,
						viaPtr:        f.viaPtr || tf != f.field.Type(),
						unexported:    f.unexported,
						visitChildren: seen.At(tf) == nil,
					})
				}
				seen.Set(tf, true)
			case f.fallback:
				fallbacks = append(fallbacks, *f)
			default:
				fields = append(fields, *f)
			}
		}
	}

	dominant := dominantFields(fields, func(f fieldV1) (string, int, bool) {
		return f.name, len(f.path), f.hasName
	})
	for i := range fields {
		if dominant[i] {
			fields[i].encodedBy = version
		}
	}
	// Only the fallback, which exists alone at the shallowest depth, is encoded
	// (see structFieldsV2.encodedFields).
	if n := len(fallbacks); n == 1 || (n > 1 && len(fallbacks[0].path) != len(fallbacks[1].path)) {
		fallbacks[0].encodedBy = version
	}
	return append(fields, fallbacks...)
}

// newFieldV1 returns the i-th field of the struct ut or nil, if the field is
// ignored by the given version of encoding/json.
//
// Other than encoding/json/v2, encoding/json does not reject invalid struct
// definitions. Depending on the version, invalid fields are ignored or encoded
// as regular field instead.
func newFieldV1(ut *types.Struct, i int, version goVersions) *fieldV1 {
	field := ut.Field(i)
	// Unexported fields are ignored, except for embedded structs of
	// unexported types, because they may have exported fields (see
	// https://github.com/breml/errchkjson/issues/93).
	if ignoredField(ut, i) || (!field.Exported() && (!field.Embedded() || !isStruct(field.Type()))) {
		return nil
	}

	tag := reflect.StructTag(ut.Tag(i)).Get("json")
	name, hasName, options := parseJSONTagV1(tag, version)
	if !hasName {
		name = field.Name()
	}
	// Other than for embedded fields, the type of a field with an option to
	// embed it may be a pointer to a pointer or a named pointer type, which
	// can not be embedded.
	_, canEmbed := indirectType(field.Type()).Underlying().(*types.Struct)
	f := &fieldV1{
		field:    field,
		name:     name,
		hasName:  hasName,
		embedded: field.Embedded() && !hasName && canEmbed,
		tagErr:   formatOptionErrorV1(field, tag),
	}
	f.unexported = !field.Exported() && f.tagErr == nil

	switch {
	case version == go126 && (options["inline"] || options["unknown"]):
		// A field with a JSON name can not be embedded and is ignored. The
		// same applies to structs with the `unknown` option and to types,
		// which can not be embedded.
		f.embedded = canEmbed
		f.fallback = isFallbackV1(field.Type())
		if f.hasName || (f.embedded && options["unknown"]) || (!f.embedded && !f.fallback) {
			return nil
		}
	case version == go127 && options["embed"] && !f.hasName:
		// Types, which can not be embedded, are encoded as regular field.
		f.embedded = canEmbed
		f.fallback = isFallbackV1(field.Type())
	}

	// Embedded structs of unexported types with a JSON name are not encoded by
	// the versions based on encoding/json/v2, if the type has marshal or
	// unmarshal methods (or the method IsZero in combination with the
	// `omitzero` option), because these methods can not be called.
	if version != legacyV1 && !field.Exported() && !f.embedded && unexportedMethodsV2(field.Type(), options["omitzero"]) {
		return nil
	}
	return f
}

// isValidNameV1 reports, if the JSON object name in a json struct tag is valid
// for encoding/json up to Go 1.26. Such a name is valid for all Go versions.
func isValidNameV1(name string) bool {
	for _, r := range name {
		if !strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", r) && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// formatOptionErrorV1 returns an error, if the json struct tag of the field
// contains a `format` option, which is rejected by encoding/json.
//
// Since Go 1.27, the option is rejected for all types, because support for it
// was removed (see https://go.dev/issue/79071). A `format` option without a
// valid value and a `format` option on an embedded struct without JSON name or
// on a field, which is not encoded because of its methods, are ignored.
func formatOptionErrorV1(field *types.Var, tag string) error {
	option, ok := formatOptionWithValue(tag)
	if !ok {
		return nil
	}
	name, options := parseJSONTag(tag)
	if field.Embedded() && name == "" && isStruct(field.Type()) {
		return nil
	}
	if !field.Exported() && unexportedMethodsV2(field.Type(), slices.Contains(options, "omitzero")) {
		return nil
	}
	return fmt.Errorf("unsafe struct tag option `%s` on field `%s` found", option, field.Name())
}

// isFallbackV1 reports, if a field of type t can be embedded as fallback (a map
// with string key or a jsontext.Value, or a pointer to one of them).
func isFallbackV1(t types.Type) bool {
	t = indirectType(t)
	if isJSONTextValue(t) {
		return true
	}
	m, ok := t.Underlying().(*types.Map)
	if !ok {
		return false
	}
	b, ok := m.Key().Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString > 0 && !implementsJSONMethods(m.Key())
}

// parseJSONTagV1 parses a json struct tag like the given version of
// encoding/json does. If the tag does not contain a JSON object name, which is
// valid for this version, hasName is false. The options are only returned for the versions based on encoding/json/v2, which continue parsing
// after malformed names and options.
func parseJSONTagV1(tag string, version goVersions) (name string, hasName bool, options map[string]bool) {
	if version == legacyV1 {
		name, _ := parseJSONTag(tag)
		return name, name != "" && isValidNameV1(name), nil
	}

	// As of Go 1.27, only the value of the `format` option may be quoted.
	consume := func(allowQuoted bool) (value string, n int, ok bool) {
		if !allowQuoted && version != go126 && strings.HasPrefix(tag, "'") {
			if n = strings.IndexByte(tag, ','); n < 0 {
				n = len(tag)
			}
			return "", n, false
		}
		return consumeTagOptionValue(tag)
	}

	if tag != "" && tag[0] != ',' {
		n := strings.IndexAny(tag, ",\\'\"`")
		switch {
		case n < 0:
			n = len(tag)
			name, hasName = tag, true
		case tag[n] == ',':
			name, hasName = tag[:n], true
		default:
			// A quoted or malformed name. Of a malformed name starting
			// with a letter, only the leading identifier is used.
			name, n, hasName = consume(false)
		}
		name = string([]rune(name)) // replace invalid UTF-8
		tag = tag[n:]
	}

	options = map[string]bool{}
	for tag != "" {
		tag = strings.TrimPrefix(tag, ",")
		option, n, _ := consume(false)
		tag = tag[n:]
		if value, ok := strings.CutPrefix(tag, ":"); ok && (option == "case" || option == "format") {
			tag = value
			// A malformed value is parsed as an option. As of Go 1.27,
			// the same applies to an empty value.
			if value, n, ok := consume(option == "format"); ok && (value != "" || version == go126 || option == "case") {
				tag = tag[n:]
			}
		}
		options[option] = true
	}
	return name, hasName, options
}

// dominantFields reports for each of the fields, if it is not hidden by an
// other field. If multiple fields have the same JSON object name, only the
// field, which exists alone at the shallowest depth or is uniquely tagged with
// a JSON name, is encoded. Otherwise, none of these fields is encoded.
//
// The function info returns the JSON object name of a field, its depth and if
// the name is given in the json struct tag.
func dominantFields[F any](fields []F, info func(F) (name string, depth int, hasName bool)) []bool {
	byName := map[string][]int{}
	for i, f := range fields {
		name, _, _ := info(f)
		byName[name] = append(byName[name], i)
	}
	compare := func(x, y int) int {
		_, xDepth, xHasName := info(fields[x])
		_, yDepth, yHasName := info(fields[y])
		return cmp.Or(cmp.Compare(xDepth, yDepth), boolCompare(!xHasName, !yHasName))
	}
	dominant := make([]bool, len(fields))
	for _, fs := range byName {
		slices.SortStableFunc(fs, compare)
		if len(fs) == 1 || compare(fs[0], fs[1]) != 0 {
			dominant[fs[0]] = true
		}
	}
	return dominant
}

// fieldV2 is a field of a struct, which is considered for encoding by
// encoding/json/v2.
type fieldV2 struct {
	field   *types.Var
	path    []int // index path of the field, starting at the checked struct.
	name    string
	hasName bool // the JSON object name is given in the json struct tag.
	// regular is the set of versions of encoding/json/v2, which encode the
	// field as regular JSON object member.
	regular goVersions
	// embedded is the set of versions of encoding/json/v2, which embed the
	// field (the fields of a struct are promoted, a map or a
	// jsontext.Value is encoded as additional JSON object members):
	// embedded structs without JSON name for all versions, fields with the
	// `inline` or `unknown` option for Go 1.26 and fields with the `embed`
	// option as of Go 1.27.
	embedded goVersions
	options  map[string]bool
	// formatOption is the `format` option with its value (e.g.
	// `format:'2006-01-02'`), format is the value. Both are empty without
	// a valid `format` option.
	formatOption string
	format       string
}

// embeddedV2 is a struct, whose fields are considered by encoding/json/v2.
type embeddedV2 struct {
	t             types.Type
	ut            *types.Struct
	path          []int // index path of the embedded field.
	visitChildren bool  // the embedded structs of the struct are considered.
}

// pathError is an error found for the field with the given index path.
type pathError struct {
	path []int
	err  error
	// typeError is set for errors of the type of the field, which are
	// reported after the errors of the definition of the field.
	typeError bool
}

// structFieldsV2 holds the fields of a struct as they are collected by one
// version of encoding/json/v2.
type structFieldsV2 struct {
	fields    []fieldV2   // regular fields, including the fields promoted from embedded structs.
	fallbacks []fieldV2   // embedded maps and jsontext.Value.
	errs      []pathError // errors of the struct definitions.
	root      structState // state of the checked struct itself.
	exported  int         // number of exported fields of the checked struct, which are considered for encoding.
}

// jsonSafeStructV2 checks the struct ut (the underlying type of t) according
// to the rules of encoding/json/v2.
//
// The versions of encoding/json/v2 do not embed the same fields (see
// fieldV2), the fields are therefore collected and checked for each version.
// The encoding of the struct always fails (unsupported), if it fails for every
// version.
func (e *errchkjson) jsonSafeStructV2(t types.Type, ut *types.Struct, level int, st *safeState) error {
	versions := []goVersions{go126, go127}
	collected := make([]structFieldsV2, len(versions))
	encoded := make([][]fieldV2, len(versions))
	encodedBy := map[*types.Var]goVersions{} // versions, which encode a field.
	for i, version := range versions {
		collected[i] = collectFieldsV2(t, ut, version)
		encoded[i] = collected[i].encodedFields()
		for _, f := range encoded[i] {
			encodedBy[f.field] |= version
		}
	}

	// Most of the fields are encoded by all versions, the type of a field
	// is only checked once.
	typeErrs := map[*types.Var]error{}
	checkType := func(f fieldV2) error {
		if err, ok := typeErrs[f.field]; ok {
			return err
		}
		// The zero value of a field with the `omitzero` option is omitted
		// and fields promoted from a nil embedded pointer are skipped
		// without encoding them. Nevertheless, an unsupported type is
		// reported as unsupported (see the handling of slices).
		//
		// The type of the field is only reached by the versions, which
		// encode the field.
		outerVersions := st.versions
		st.versions &= encodedBy[f.field]
		err := e.jsonSafe(f.field.Type(), level+1, false, st)
		st.versions = outerVersions
		typeErrs[f.field] = err
		return err
	}

	var errs []pathError
	versionErrs := map[goVersions][]pathError{}
	var rejected goVersions // versions, for which the encoding always fails.
	var root structState
	exported := 0
	for i, version := range versions {
		c := collected[i]
		// The state of the checked struct itself does not depend on the
		// version.
		root, exported = c.root, c.exported
		fieldErrs := c.errs
		for _, f := range encoded[i] {
			err := checkType(f)
			if version == go126 && f.format != "" {
				// The `format` option is only supported by
				// encoding/json/v2 of Go 1.26, where it depends on the
				// type of the field. Since the option is rejected by
				// Go 1.27, an unsupported value is rejected by all
				// versions.
				elem, _ := derefPointers(f.field.Type())
				switch {
				case !formatSupportedGo126(f.field.Type(), f.format):
					err = newUnsupportedError(fmt.Errorf("unsupported struct tag option `%s` on field `%s` found: invalid value for type `%s`", f.formatOption, f.field.Name(), f.field.Type().String()))
				case isTimeDuration(elem):
					// time.Duration is only supported with the
					// `format` option.
					err = nil
				}
			}
			if err != nil {
				fieldErrs = append(fieldErrs, pathError{path: f.path, err: err, typeError: true})
			}
		}
		for _, pe := range fieldErrs {
			ve, isVersionError := pe.err.(versionError)
			switch {
			case isUnsupported(pe.err):
				rejected |= version
			case isVersionError && ve.versions&version != 0:
				rejected |= version
			case isVersionError:
				// Not rejected by this version, the encoding can still
				// fail for some values.
				if ve.other == nil {
					continue
				}
				pe.err = ve.other
			}
			errs = append(errs, pe)
			versionErrs[version] = append(versionErrs[version], pe)
		}
	}

	// Report the first error in the order of the fields, but an unsupported
	// type takes precedence over an unsafe type or struct tag.
	comparePath := func(a, b pathError) int {
		return cmp.Or(slices.Compare(a.path, b.path), boolCompare(a.typeError, b.typeError))
	}
	slices.SortStableFunc(errs, comparePath)
	if len(errs) > 0 {
		first := errs[0].err
		switch rejected {
		case 0:
			return first
		case allVersions:
			for _, pe := range errs {
				if isUnsupported(pe.err) {
					return pe.err
				}
			}
			return newUnsupportedError(fmt.Errorf("unsupported struct definition (rejected by all versions of encoding/json/v2) found: %v", first))
		default:
			ve := versionError{err: demoteUnsupported(first), versions: rejected}
			if others := versionErrs[allVersions&^rejected]; len(others) > 0 {
				ve.other = slices.MinFunc(others, comparePath).err
			}
			return ve
		}
	}
	if e.reportNoExported && level == 0 && exported == 0 {
		return newNoexportedError(fmt.Errorf("struct does not export any field"))
	}
	// encoding/json/v2 rejects structs, which have fields, but neither a
	// field considered for encoding nor any json struct tag.
	if ut.NumFields() > 0 && !root.hasAnyJSONField && !root.hasAnyJSONTag {
		return newUnsupportedError(fmt.Errorf("unsupported struct `%s` without exported fields found", t.String()))
	}
	return nil
}

// collectFieldsV2 collects the fields of the struct ut (the underlying type of
// t) like the given version of encoding/json/v2 does.
//
// The fields of embedded structs are collected with a breadth-first search.
// An embedded struct, which has been visited already, is not visited again,
// therefore embedding a struct in itself (e.g. `type T struct{ *T }`) is not
// recursive.
func collectFieldsV2(t types.Type, ut *types.Struct, version goVersions) structFieldsV2 {
	var c structFieldsV2
	queue := []embeddedV2{{t: t, ut: ut, visitChildren: true}}
	// encoding/json/v2 tracks the visited structs by their reflect.Type.
	// Identical types (e.g. an alias and the aliased type or two identical
	// unnamed struct types) are the same reflect.Type, the visited structs
	// are therefore tracked by type identity instead of by types.Type.
	var seen typeutil.Map
	seen.Set(t, true)
	for qi := 0; qi < len(queue); qi++ {
		qe := queue[qi]
		s := structState{names: map[string]goVersions{}}
		for i := range qe.ut.NumFields() {
			path := append(slices.Clip(qe.path), i)
			f, err := checkFieldV2(qe.ut, i, qe.t, &s)
			if err != nil {
				c.errs = append(c.errs, pathError{path: path, err: err})
			}
			if f == nil {
				continue
			}
			if qi == 0 && f.field.Exported() {
				c.exported++
			}
			f.path = path
			switch {
			case f.embedded&version != 0:
				tf := indirectType(f.field.Type())
				if tut, ok := tf.Underlying().(*types.Struct); ok {
					if qe.visitChildren {
						queue = append(queue, embeddedV2{
							t:             tf,
							ut:            tut,
							path:          path,
							visitChildren: seen.At(tf) == nil,
						})
					}
					seen.Set(tf, true)
					continue
				}
				// Other types than maps and jsontext.Value can not be
				// embedded, which is reported by checkFieldV2.
				if _, ok := tf.Underlying().(*types.Map); ok || isJSONTextValue(tf) {
					c.fallbacks = append(c.fallbacks, *f)
				}
			case f.regular&version != 0:
				c.fields = append(c.fields, *f)
			}
		}
		if qi == 0 {
			// The checked struct itself is handled by the caller, because
			// the report-no-exported flag takes precedence.
			c.root = s
			continue
		}
		if qe.ut.NumFields() > 0 && !s.hasAnyJSONField && !s.hasAnyJSONTag {
			c.errs = append(c.errs, pathError{
				path: append(slices.Clip(qe.path), math.MaxInt),
				err:  newUnsupportedError(fmt.Errorf("unsupported struct `%s` without exported fields found", qe.t.String())),
			})
		}
	}
	return c
}

// encodedFields returns the fields, which are encoded (see dominantFields). Of
// the embedded maps and jsontext.Value, only the one, which exists alone at the
// shallowest depth, is encoded.
func (c structFieldsV2) encodedFields() []fieldV2 {
	dominant := dominantFields(c.fields, func(f fieldV2) (string, int, bool) {
		return f.name, len(f.path), f.hasName
	})
	var encoded []fieldV2
	for i, f := range c.fields {
		if dominant[i] {
			encoded = append(encoded, f)
		}
	}
	// The fields are collected breadth-first, the first embedded map or
	// jsontext.Value is therefore the least nested one.
	if n := len(c.fallbacks); n == 1 || (n > 1 && len(c.fallbacks[0].path) != len(c.fallbacks[1].path)) {
		encoded = append(encoded, c.fallbacks[0])
	}
	return encoded
}

func boolCompare(x, y bool) int {
	switch {
	case x == y:
		return 0
	case !x:
		return -1
	default:
		return +1
	}
}

// structState holds the state collected while checking the fields of a
// struct according to the rules of encoding/json/v2.
type structState struct {
	hasAnyJSONTag   bool // any field has a json struct tag (including `json:"-"`).
	hasAnyJSONField bool // any field is considered for encoding.
	// names contains the JSON object names of the direct fields with the
	// versions of encoding/json/v2, for which the name is used by a
	// regular field.
	names map[string]goVersions
	// fallbacks contains the versions of encoding/json/v2, for which a
	// direct field is an embedded map or jsontext.Value.
	fallbacks goVersions
}

// checkFieldV2 checks the definition of the i-th field of the struct ut (the
// underlying type of t) according to the rules of encoding/json/v2.
//
// If the field is considered for encoding, it is returned. The returned error
// is related to the definition of the field, not to its type.
func checkFieldV2(ut *types.Struct, i int, t types.Type, s *structState) (*fieldV2, error) {
	field := ut.Field(i)
	tag, hasTag := reflect.StructTag(ut.Tag(i)).Lookup("json")
	s.hasAnyJSONTag = s.hasAnyJSONTag || hasTag
	if tag == "-" {
		// Fields omitted in json can be ignored
		return nil, nil
	}
	if !field.Exported() && !field.Embedded() {
		if hasTag {
			// encoding/json/v2 rejects json struct tags (other than
			// `json:"-"`) on unexported fields.
			return nil, newUnsupportedError(fmt.Errorf("unsupported struct tag on unexported field `%s` found", field.Name()))
		}
		// Otherwise, unexported fields are ignored.
		return nil, nil
	}
	s.hasAnyJSONField = true
	if !field.Exported() && !isStruct(field.Type()) {
		// encoding/json/v2 rejects embedded fields of unexported non-struct
		// types (with or without a JSON name). The exported fields of
		// embedded structs of unexported types are encoded.
		return nil, newUnsupportedError(fmt.Errorf("unsupported embedded field `%s` of unexported non-struct type found", field.Name()))
	}

	name, options := parseJSONTagV2(tag)
	return checkJSONTagV2(t, field, name, options, s)
}

// checkJSONTagV2 checks the json struct tag of the field, which is
// considered for encoding, according to the rules of encoding/json/v2. It
// returns the field with its JSON object name and how it is encoded by the
// versions of encoding/json/v2.
//
// Errors for struct tags, which are rejected by all supported versions of
// encoding/json/v2, are unsupported errors (the encoding of the struct always
// fails). Struct tags, which are only rejected by some versions, are unsafe.
func checkJSONTagV2(t types.Type, field *types.Var, name string, options []string, s *structState) (*fieldV2, error) {
	f := &fieldV2{
		field:   field,
		name:    name,
		hasName: name != "",
	}
	if name == "" {
		f.name = field.Name()
	}
	var errs []error
	quotedName := strings.HasPrefix(name, "'")
	switch {
	case quotedName:
		// Single-quoted names are only supported by encoding/json/v2 of
		// Go 1.26.
		unquoted, n, ok := consumeTagOptionValue(name)
		if !ok || n != len(name) {
			errs = append(errs, newUnsupportedError(fmt.Errorf("unsupported JSON object name `%s` on field `%s` found", name, field.Name())))
			break
		}
		f.name = unquoted
		errs = append(errs, newVersionError(go127, fmt.Errorf("unsafe JSON object name `%s` on field `%s` found", name, field.Name())))
	case strings.ContainsAny(name, "\\'\"`"):
		// encoding/json/v2 rejects JSON object names containing a backslash
		// or quote characters.
		errs = append(errs, newUnsupportedError(fmt.Errorf("unsupported JSON object name `%s` on field `%s` found", name, field.Name())))
	}
	if !utf8.ValidString(name) {
		errs = append(errs, newUnsupportedError(fmt.Errorf("unsupported JSON object name with invalid UTF-8 on field `%s` found", field.Name())))
	}
	// encoding/json/v2 of Go 1.26 (GOEXPERIMENT=jsonv2) rejects the JSON
	// object name `-` (e.g. `json:"-,omitempty"`).
	if name == "-" {
		errs = append(errs, newVersionError(go126, fmt.Errorf("unsafe JSON object name `-` on field `%s` found", field.Name())))
	}
	// encoding/json/v2 rejects embedded fields of non-struct types
	// (e.g. named basic types, slices or interfaces) without a JSON name.
	if field.Embedded() && name == "" && !isStruct(field.Type()) {
		errs = append(errs, newUnsupportedError(fmt.Errorf("unsupported embedded field `%s` of non-struct type without JSON name found", field.Name())))
	}
	for _, option := range options {
		// Since Go 1.27, the `format` option is rejected for all types,
		// because support for it was removed (see
		// https://go.dev/issue/79071).
		if value, ok := strings.CutPrefix(option, "format:"); ok {
			errs = append(errs, newVersionError(go127, fmt.Errorf("unsafe struct tag option `%s` on field `%s` found", option, field.Name())))
			if format, n, ok := consumeTagOptionValue(value); ok && n == len(value) && format != "" {
				f.formatOption, f.format = option, format
			}
		}
		// encoding/json/v2 of Go 1.27 rejects the `string` option on
		// non-numeric types, unless the type has marshal methods.
		if option == "string" && rejectsStringOptionV2(field.Type()) {
			errs = append(errs, newVersionError(go127, fmt.Errorf("unsafe struct tag option `%s` on field `%s` found", option, field.Name())))
		}
	}
	seenOptions, err := checkJSONTagOptionsV2(field.Name(), options)
	errs = append(errs, err)
	f.options = seenOptions

	// Embedded structs without JSON name are embedded by all versions of
	// encoding/json/v2. Fields with the `inline` or `unknown` options are
	// embedded by encoding/json/v2 of Go 1.26 (GOEXPERIMENT=jsonv2), where
	// the `embed` option is not known. As of Go 1.27, it is the other way
	// around. Otherwise, the field is a regular field.
	if field.Embedded() && name == "" && isStruct(field.Type()) {
		f.embedded = allVersions
	}
	if seenOptions["inline"] || seenOptions["unknown"] {
		f.embedded |= go126
	}
	if seenOptions["embed"] {
		f.embedded |= go127
	}
	f.regular = allVersions &^ f.embedded
	if quotedName {
		f.regular &^= go127
	}

	var embedErrs [2]error
	for i, version := range []goVersions{go126, go127} {
		if f.embedded&version != 0 {
			embedErrs[i] = checkJSONEmbedV2(field.Type(), name, seenOptions, version)
		}
	}
	if embedErrs[0] != nil && embedErrs[1] != nil && embedErrs[0].Error() == embedErrs[1].Error() {
		errs = append(errs, newUnsupportedError(fmt.Errorf("unsupported embedded field `%s` found: %v", field.Name(), embedErrs[0])))
	} else {
		for i, version := range []goVersions{go126, go127} {
			if embedErrs[i] != nil {
				errs = append(errs, newVersionError(version, fmt.Errorf("unsafe embedded field `%s` found: %v", field.Name(), embedErrs[i])))
			}
		}
	}

	// encoding/json/v2 rejects structs, which embed more than one map or
	// jsontext.Value.
	if _, ok := indirectType(field.Type()).Underlying().(*types.Struct); !ok && f.embedded != 0 {
		if conflict := s.fallbacks & f.embedded; conflict != 0 {
			errs = append(errs, newVersionsError(conflict, "embedded field `%s` found: only one map or jsontext.Value can be embedded in struct `%s`", field.Name(), t.String()))
		}
		s.fallbacks |= f.embedded
	}

	// Embedded struct of an unexported type, which is encoded as regular
	// field (e.g. because of a JSON name). Methods of the unexported type
	// can not be called.
	if !field.Exported() && f.regular != 0 && unexportedMethodsV2(field.Type(), seenOptions["omitzero"]) {
		errs = append(errs, newVersionsError(f.regular, "field `%s` of unexported type with methods for JSON encoding found", field.Name()))
	}

	// encoding/json/v2 rejects structs, where two direct regular fields
	// use the same JSON object name. Conflicts with fields promoted from
	// embedded structs are not an error, they are resolved by the Go
	// embedding rules.
	if f.regular != 0 {
		if conflict := s.names[f.name] & f.regular; conflict != 0 {
			errs = append(errs, newVersionsError(conflict, "duplicate JSON object name `%s` in struct `%s` found", f.name, t.String()))
		}
		s.names[f.name] |= f.regular
	}
	return f, combineErrors(errs...)
}

// newVersionsError returns an error for a struct definition, which is
// rejected by the given versions of encoding/json/v2: an unsupported error,
// if it is rejected by all versions, an unsafe error otherwise.
func newVersionsError(versions goVersions, format string, a ...any) error {
	if versions == allVersions {
		return newUnsupportedError(fmt.Errorf("unsupported "+format, a...))
	}
	return newVersionError(versions, fmt.Errorf("unsafe "+format, a...))
}

// combineErrors returns the first unsupported error of errs. Otherwise, if
// the struct definition errors of errs together are rejected by all versions
// of encoding/json/v2, an unsupported error is returned. Otherwise, the first
// non-nil error is returned.
func combineErrors(errs ...error) error {
	var first, other error
	var versions goVersions
	for _, err := range errs {
		if err == nil {
			continue
		}
		if isUnsupported(err) {
			return err
		}
		if first == nil {
			first = err
		}
		// The error for the versions, which do not reject the struct
		// definition.
		if ve, ok := err.(versionError); ok {
			versions |= ve.versions
			err = ve.other
		}
		if other == nil {
			other = err
		}
	}
	switch {
	case first == nil:
		return nil
	case versions == allVersions:
		return newUnsupportedError(fmt.Errorf("unsupported struct definition (rejected by all versions of encoding/json/v2) found: %v", first))
	case versions != 0:
		return versionError{err: demoteUnsupported(first), versions: versions, other: other}
	}
	return first
}

// unexportedMethodsV2 reports, if encoding/json/v2 rejects an embedded struct
// field of the unexported type t (or *t) with a JSON name, because methods of
// the type can not be called.
func unexportedMethodsV2(t types.Type, omitzero bool) bool {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	return implementsJSONMethods(t) || (omitzero && implementsIsZero(t))
}

// isUnsupported reports, if err is an unsupported error.
func isUnsupported(err error) bool {
	_, ok := err.(unsupported)
	return ok
}

// demotedError is an unsupported error, which has been turned into an unsafe
// error.
type demotedError struct {
	err error
}

func (d demotedError) Error() string {
	return d.err.Error()
}

// isDemoted reports, if err is an unsupported error, which has been turned into
// an unsafe error.
func isDemoted(err error) bool {
	_, ok := err.(demotedError)
	return ok
}

// demoteUnsupported turns an unsupported error into an unsafe error. It is
// used, where the encoding of a type may be changed (e.g. by encoder options)
// or depends on the version of encoding/json or encoding/json/v2. The versions
// of a version specific struct definition error are removed as well.
func demoteUnsupported(err error) error {
	if isUnsupported(err) {
		return demotedError{err: err}
	}
	if ve, ok := err.(versionError); ok {
		return ve.err
	}
	return err
}

// goVersions is a set of versions of encoding/json/v2 or encoding/json.
type goVersions uint8

const (
	go126       goVersions = 1 << iota // encoding/json/v2 of Go 1.26 (GOEXPERIMENT=jsonv2).
	go127                              // encoding/json/v2 as of Go 1.27.
	allVersions            = go126 | go127

	// legacyV1 is encoding/json, if it is not based on encoding/json/v2 (by
	// default up to Go 1.26, with GOEXPERIMENT=nojsonv2 as of Go 1.27).
	legacyV1      goVersions = 1 << 2
	allVersionsV1            = legacyV1 | allVersions
)

// versionsV1 contains the versions of encoding/json. For encoding/json, go126
// and go127 are the versions based on encoding/json/v2: Go 1.26 with
// GOEXPERIMENT=jsonv2 and, by default, as of Go 1.27.
var versionsV1 = []goVersions{legacyV1, go126, go127}

// versionError is an unsafe error for a struct definition, which is rejected
// by the given versions of encoding/json/v2 (for all values).
type versionError struct {
	err      error
	versions goVersions
	// other is the error (unsafe) for the versions of encoding/json/v2,
	// which do not reject the struct definition. If it is nil, the
	// encoding with these versions is safe.
	other error
}

func (v versionError) Error() string {
	return v.err.Error()
}

// newVersionError returns an error for a struct definition, which is rejected
// by the given versions of encoding/json/v2.
func newVersionError(versions goVersions, err error) error {
	if ve, ok := err.(versionError); ok {
		err = ve.err
	}
	return versionError{err: err, versions: versions}
}

func jsonSafeMapKey(t types.Type, v2 bool) error {
	if implementsMarshaler(t, v2) || (v2 && isTimeDuration(t)) {
		return fmt.Errorf("unsafe type `%s` as map key found", t.String())
	}
	switch ut := t.Underlying().(type) {
	case *types.Basic:
		if ut.Info()&types.IsString > 0 && (t.String() == "encoding/json.Number" || v2) {
			return fmt.Errorf("unsafe type `%s` as map key found", t.String())
		}
		if ut.Info()&allowedMapKeyBasicTypes > 0 { // int-family, string
			return nil
		}
		// encoding/json/v2 supports float map keys, but NaN and Inf values fail.
		if v2 && ut.Info()&types.IsFloat > 0 {
			return fmt.Errorf("unsafe type `%s` as map key found", t.String())
		}
		// E.g. bool, float32, float64, complex64, complex128
		return newUnsupportedError(fmt.Errorf("unsupported type `%s` as map key found", t.String()))
	case *types.Interface:
		return fmt.Errorf("unsafe type `%s` as map key found", t.String())
	case *types.Array:
		// encoding/json/v2 encodes arrays of bytes as base64 encoded string.
		if v2 && isByte(ut.Elem()) {
			return nil
		}
		return newUnsupportedError(fmt.Errorf("unsupported type `%s` as map key found", t.String()))
	case *types.Pointer:
		if !v2 {
			return newUnsupportedError(fmt.Errorf("unsupported type `%s` as map key found", t.String()))
		}
		// encoding/json/v2 encodes pointer map keys like the pointed to
		// value, but fails for nil pointers.
		return fmt.Errorf("unsafe type `%s` as map key found", t.String())
	default:
		// E.g. struct composed solely of basic types, that are comparable
		return newUnsupportedError(fmt.Errorf("unsupported type `%s` as map key found", t.String()))
	}
}

// jsonTagOptionsV2 are the json struct tag options known by encoding/json/v2.
// The options `inline` and `unknown` are only known by encoding/json/v2 of
// Go 1.26 (GOEXPERIMENT=jsonv2), they have been replaced by `embed` in Go 1.27.
var jsonTagOptionsV2 = []string{"case", "embed", "inline", "unknown", "omitzero", "omitempty", "string", "format"}

// checkJSONTagOptionsV2 checks the json struct tag options (as returned by
// parseJSONTag) of the field fieldName according to the rules of
// encoding/json/v2. It returns the set of options. Unknown options are ignored
// by encoding/json/v2, unless they appear more than once.
//
// If an option is rejected by all supported versions of encoding/json/v2, an
// unsupported error is returned, if it is only rejected by some versions, a
// version specific (unsafe) error is returned.
func checkJSONTagOptionsV2(fieldName string, options []string) (map[string]bool, error) {
	seen := map[string]bool{}
	var errs []error
	report := func(option string, versions goVersions, reason string) {
		if versions == allVersions {
			errs = append(errs, newUnsupportedError(fmt.Errorf("unsupported struct tag option `%s` on field `%s` found: %s", option, fieldName, reason)))
			return
		}
		errs = append(errs, newVersionError(versions, fmt.Errorf("unsafe struct tag option `%s` on field `%s` found: %s", option, fieldName, reason)))
	}
	wasFormat := false
	seenQuoted := map[string]bool{}
	for _, option := range options {
		// encoding/json/v2 of Go 1.26 requires the `format` option to be
		// the last option. As of Go 1.27, the option is rejected anyway.
		if wasFormat {
			report(option, allVersions, "the `format` option must be specified last")
		}
		// Options are Go identifiers, optionally followed by `:value` for
		// the `case` and `format` options.
		ident := ""
		if r, _ := utf8.DecodeRuneInString(option); r == '_' || unicode.IsLetter(r) {
			ident = option[:len(option)-len(strings.TrimLeftFunc(option, isLetterOrDigit))]
		}
		rest := option[len(ident):]

		switch ident {
		case "":
			// E.g. trailing comma, empty or quoted option. encoding/json/v2
			// of Go 1.26 accepts valid single-quoted options, unless they
			// only consist of letters and digits (e.g. `'omitempty'`) or
			// appear more than once.
			value, n, ok := consumeTagOptionValue(option)
			switch {
			case !ok || n != len(option) || strings.TrimFunc(value, isLetterOrDigit) == "":
				report(option, allVersions, "malformed option")
			case seenQuoted[value]:
				report(option, allVersions, "duplicate option")
			default:
				report(option, go127, "malformed option")
			}
			seenQuoted[value] = true
			continue
		case "case":
			if rest != ":ignore" && rest != ":strict" {
				report(option, allVersions, "invalid value, only `case:ignore` and `case:strict` are supported")
			}
		case "format":
			// The `format` option with a value is reported by the caller.
			// A missing or malformed value (neither a Go identifier nor a
			// single-quoted string) is rejected by all versions.
			value, hasValue := strings.CutPrefix(rest, ":")
			if !hasValue {
				report(option, allVersions, "missing value for `format`")
			} else if _, n, ok := consumeTagOptionValue(value); !ok || n != len(value) {
				report(option, allVersions, "malformed value for `format`")
			} else {
				wasFormat = true
			}
		default:
			if rest != "" {
				report(option, allVersions, "malformed option")
			}
			// encoding/json/v2 rejects options resembling a known option
			// (e.g. `omitEmpty` or `omit_empty`). The options `embed`,
			// `inline` and `unknown` are only known by some versions.
			normalized := strings.ReplaceAll(strings.ToLower(ident), "_", "")
			if normalized != ident && slices.Contains(jsonTagOptionsV2, normalized) {
				versions := allVersions
				switch normalized {
				case "embed":
					versions = go127
				case "inline", "unknown":
					versions = go126
				}
				report(option, versions, fmt.Sprintf("invalid spelling of `%s`", normalized))
			}
		}

		if seen[ident] {
			report(option, allVersions, "duplicate option")
		}
		seen[ident] = true
	}
	return seen, combineErrors(errs...)
}

// checkJSONEmbedV2 checks a field, which is embedded by the given version of
// encoding/json/v2, according to the rules of that version.
func checkJSONEmbedV2(t types.Type, name string, options map[string]bool, version goVersions) error {
	if name != "" {
		return fmt.Errorf("JSON object name `%s` is not allowed", name)
	}
	if version == go126 && options["inline"] && options["unknown"] {
		return fmt.Errorf("options `inline` and `unknown` can not be combined")
	}
	for _, option := range jsonTagOptionsV2 {
		switch option {
		case "embed", "inline", "unknown":
			continue
		}
		if options[option] {
			return fmt.Errorf("option `%s` is not allowed, only `embed` is supported", option)
		}
	}

	// Pointers to the embedded type are allowed.
	t = indirectType(t)
	if isJSONTextValue(t) {
		return nil
	}
	// The fields to embed can not be determined, if the type customizes its
	// encoding or decoding.
	if implementsJSONMethods(t) {
		return fmt.Errorf("type `%s` must not implement marshal or unmarshal methods", t.String())
	}
	switch ut := t.Underlying().(type) {
	case *types.Struct:
		if version == go126 && options["unknown"] {
			return fmt.Errorf("type `%s` must be a map with string key or jsontext.Value for option `unknown`", t.String())
		}
		return nil
	case *types.Map:
		if b, ok := ut.Key().Underlying().(*types.Basic); ok && b.Info()&types.IsString > 0 {
			if implementsJSONMethods(ut.Key()) {
				return fmt.Errorf("map key type `%s` must not implement marshal or unmarshal methods", ut.Key().String())
			}
			return nil
		}
	}
	return fmt.Errorf("type `%s` must be a struct, a map with string key or jsontext.Value", t.String())
}

// indirectType returns the type t points to, if t is an unnamed pointer type.
// Otherwise, t is returned.
func indirectType(t types.Type) types.Type {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

// formatSupportedGo126 reports, if encoding/json/v2 of Go 1.26
// (GOEXPERIMENT=jsonv2) supports the given non-empty value of the `format`
// option for a field of type t. Otherwise, the encoding of the field fails
// for all values. As for other types, a nil pointer is not considered.
func formatSupportedGo126(t types.Type, format string) bool {
	t, ok := derefPointers(t)
	if !ok {
		return true
	}
	switch {
	case isNamedType(t, "time", "Time"):
		switch format {
		case "ANSIC", "UnixDate", "RubyDate", "RFC822", "RFC822Z", "RFC850", "RFC1123", "RFC1123Z",
			"RFC3339", "RFC3339Nano", "Kitchen", "Stamp", "StampMilli", "StampMicro", "StampNano",
			"DateTime", "DateOnly", "TimeOnly", "unix", "unixmilli", "unixmicro", "unixnano":
			return true
		}
		// Other values are layouts for time.Time.Format, unless they are
		// Go identifiers.
		return strings.TrimFunc(format, isLetterOrDigit) != ""
	case isTimeDuration(t):
		switch format {
		case "units", "sec", "milli", "micro", "nano", "iso8601":
			return true
		}
		return false
	}
	if _, ok := t.Underlying().(*types.Interface); ok {
		return false
	}
	// The option is not considered, if the methods of a type are called.
	if implementsMarshaler(t, true) {
		return true
	}
	isBytesFormat := func(elem types.Type) bool {
		if !isByte(elem) {
			return false
		}
		switch format {
		case "base64", "base64url", "base32", "base32hex", "base16", "hex", "array":
			return true
		}
		return false
	}
	switch ut := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case ut.Info()&types.IsFloat != 0:
			return format == "nonfinite"
		case ut.Info()&allowedBasicTypes != 0: // bool, int-family, string
			return false
		}
	case *types.Slice:
		if isByte(ut.Elem()) {
			return isBytesFormat(ut.Elem())
		}
		return format == "emitnull" || format == "emitempty"
	case *types.Array:
		return isBytesFormat(ut.Elem())
	case *types.Map:
		return format == "emitnull" || format == "emitempty"
	case *types.Struct:
		return false
	}
	// Types, which are not supported anyway (e.g. channels).
	return true
}

// isJSONTextValue reports, if t is encoding/json/jsontext.Value.
func isJSONTextValue(t types.Type) bool {
	return isNamedType(t, "encoding/json/jsontext", "Value")
}

// formatOptionWithValue reports, if the json struct tag contains a `format`
// option with a value, which is accepted by the parser of the json struct tag
// (a Go identifier or a non-empty single-quoted string), and returns the
// option. Since Go 1.27, encoding/json rejects such options. Without a valid
// value, the option is ignored by encoding/json.
func formatOptionWithValue(tag string) (string, bool) {
	_, rest, found := strings.Cut(tag, ",")
	for found {
		if value, ok := strings.CutPrefix(rest, "format:"); ok {
			v, n, ok := consumeTagOptionValue(value)
			if ok && v != "" {
				return "format:" + value[:n], true
			}
			rest = value[n:]
		}
		_, rest, found = strings.Cut(rest, ",")
	}
	return "", false
}

// consumeTagOptionValue parses the value of a json struct tag option (a Go
// identifier or a single-quoted string) at the start of in, like the parser of
// encoding/json/v2 does. It returns the value and the number of consumed
// bytes. If the value is malformed, ok is false and the bytes up to the next
// comma are consumed.
func consumeTagOptionValue(in string) (value string, n int, ok bool) {
	i := strings.IndexByte(in, ',')
	if i < 0 {
		i = len(in)
	}

	switch r, _ := utf8.DecodeRuneInString(in); {
	case r == '_' || unicode.IsLetter(r):
		n := len(in) - len(strings.TrimLeftFunc(in, isLetterOrDigit))
		return in[:n], n, true
	case r == '\'':
		// Convert the single-quoted string to a double-quoted string and
		// rely on strconv.Unquote to handle the rest.
		inEscape := false
		b := []byte{'"'}
		n := len("'")
		for len(in) > n {
			r, rn := utf8.DecodeRuneInString(in[n:])
			switch {
			case inEscape:
				if r == '\'' {
					b = b[:len(b)-1] // remove escape character: `\'` => `'`
				}
				inEscape = false
			case r == '\\':
				inEscape = true
			case r == '"':
				b = append(b, '\\') // insert escape character: `"` => `\"`
			case r == '\'':
				b = append(b, '"')
				n += len("'")
				out, err := strconv.Unquote(string(b))
				if err != nil {
					return "", i, false
				}
				return out, n, true
			}
			b = append(b, in[n:][:rn]...)
			n += rn
		}
		// Single-quoted string not terminated.
		return "", i, false
	default:
		return "", i, false
	}
}

// isByte reports, if t is the predeclared type byte (uint8). Named byte types
// are not considered.
func isByte(t types.Type) bool {
	b, ok := types.Unalias(t).(*types.Basic)
	return ok && b.Kind() == types.Uint8
}

// isLetterOrDigit reports, if r is allowed in a json struct tag option.
func isLetterOrDigit(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// parseJSONTag splits a json struct tag into the name and the options.
func parseJSONTag(tag string) (string, []string) {
	name, rest, found := strings.Cut(tag, ",")
	if !found {
		return name, nil
	}
	return name, strings.Split(rest, ",")
}

// parseJSONTagV2 splits a json struct tag into the name and the options like
// encoding/json/v2 of Go 1.26 does. Other than with parseJSONTag, a
// single-quoted name, a single-quoted option and a single-quoted value of the
// `format` option may contain commas (e.g. `json:",format:'2006-01-02,
// 15:04'"`). Since Go 1.27, only the value of the `format` option may be
// quoted, single-quoted names and options are rejected.
func parseJSONTagV2(tag string) (string, []string) {
	n := strings.IndexByte(tag, ',')
	if n < 0 {
		n = len(tag)
	}
	if strings.HasPrefix(tag, "'") {
		if _, quoted, ok := consumeTagOptionValue(tag); ok && (quoted == len(tag) || tag[quoted] == ',') {
			n = quoted
		}
	}
	name := tag[:n]
	if n == len(tag) {
		return name, nil
	}
	rest := tag[n+len(","):]
	var options []string
	for {
		n := tagOptionLenV2(rest)
		options = append(options, rest[:n])
		if n == len(rest) {
			return name, options
		}
		rest = rest[n+len(","):]
	}
}

// tagOptionLenV2 returns the length of the json struct tag option at the
// start of in. The option ends at the next comma, unless the comma is part of
// a valid single-quoted string, which is followed by a comma or the end of
// the json struct tag.
func tagOptionLenV2(in string) int {
	end := strings.IndexByte(in, ',')
	if end < 0 {
		return len(in)
	}
	quoted := strings.TrimPrefix(in, "format:")
	if !strings.HasPrefix(quoted, "'") {
		return end
	}
	_, n, ok := consumeTagOptionValue(quoted)
	n += len(in) - len(quoted)
	if ok && (n == len(in) || in[n] == ',') {
		return n
	}
	return end
}

// derefPointers returns the type t points to, after dereferencing all
// pointers. For a named pointer type referencing itself (e.g. `type P *P`),
// ok is false.
func derefPointers(t types.Type) (elem types.Type, ok bool) {
	seen := map[types.Type]bool{}
	for {
		p, isPointer := t.Underlying().(*types.Pointer)
		if !isPointer {
			return t, true
		}
		if seen[t] {
			return t, false
		}
		seen[t] = true
		t = p.Elem()
	}
}

// isNumeric reports, if t (after dereferencing pointers) is an integer or
// float type. A named pointer type referencing itself (e.g. `type P *P`) is
// considered numeric, because no value of such a type ends in a non-numeric
// value (only nil or a cycle).
func isNumeric(t types.Type) bool {
	t, ok := derefPointers(t)
	if !ok {
		return true
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsInteger|types.IsFloat) > 0
}

// rejectsStringOptionV2 reports, if encoding/json/v2 of Go 1.27 rejects the
// `string` option on a field of type t. The option is only valid for numeric
// types. For types with marshal methods (other than time.Time), the methods
// are called without considering the option.
func rejectsStringOptionV2(t types.Type) bool {
	if isNumeric(t) {
		return false
	}
	t, _ = derefPointers(t)
	if _, ok := t.Underlying().(*types.Interface); ok || isNamedType(t, "time", "Time") {
		return true
	}
	return !implementsMarshaler(t, true)
}

// isStruct reports, if t is a struct or a pointer to a struct.
func isStruct(t types.Type) bool {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	_, ok := t.Underlying().(*types.Struct)
	return ok
}

// isTimeDuration reports, if t is time.Duration.
func isTimeDuration(t types.Type) bool {
	return isNamedType(t, "time", "Duration")
}

// isNamedType reports, if t is the type name of the package pkgPath.
func isNamedType(t types.Type, pkgPath string, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := n.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == pkgPath && obj.Name() == name
}

// implementsMarshaler reports, if t implements one of the interfaces, which
// allow a type to customize its JSON encoding (and therefore may return an error).
//
// If ptrMethods is true, the method set of *t is considered as well. These
// methods are always called by encoding/json/v2, while encoding/json only calls
// them for addressable values.
func implementsMarshaler(t types.Type, ptrMethods bool) bool {
	if implementsMarshalerMethodSet(t) {
		return true
	}
	if !ptrMethods {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Interface:
		return false
	}
	return implementsMarshalerMethodSet(types.NewPointer(t))
}

// implementsMarshalerMethodSet reports, if the method set of t contains one
// of the methods, which allow a type to customize its JSON encoding.
func implementsMarshalerMethodSet(t types.Type) bool {
	return types.Implements(t, textMarshalerInterface()) ||
		types.Implements(t, jsonMarshalerInterface()) ||
		types.Implements(t, textAppenderInterface()) ||
		implementsJSONMarshalerTo(t)
}

// implementsJSONMethods reports, if t or *t implements one of the interfaces,
// which allow a type to customize its JSON encoding or decoding.
func implementsJSONMethods(t types.Type) bool {
	return implementsMarshalerMethodSet(t) || implementsUnmarshalerMethodSet(t) ||
		implementsMarshalerMethodSet(types.NewPointer(t)) || implementsUnmarshalerMethodSet(types.NewPointer(t))
}

// implementsUnmarshalerMethodSet reports, if the method set of t contains one
// of the methods, which allow a type to customize its JSON decoding.
func implementsUnmarshalerMethodSet(t types.Type) bool {
	return types.Implements(t, unmarshalerInterface("UnmarshalText")) ||
		types.Implements(t, unmarshalerInterface("UnmarshalJSON")) ||
		implementsJSONTextMethod(t, "UnmarshalJSONFrom", "Decoder")
}

// implementsIsZero reports, if t or *t implements the method IsZero() bool,
// which is used by encoding/json/v2 for the `omitzero` option.
func implementsIsZero(t types.Type) bool {
	isZeroer := types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, nil, "IsZero", types.NewSignatureType(
			nil, nil, nil, nil,
			types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.Bool])),
			false)),
	}, nil)
	isZeroer.Complete()
	return types.Implements(t, isZeroer) || types.Implements(types.NewPointer(t), isZeroer)
}

// Construct *types.Interface for interface encoding.TextMarshaler
//
//	type TextMarshaler interface {
//	    MarshalText() (text []byte, err error)
//	}
func textMarshalerInterface() *types.Interface {
	textMarshalerInterface := types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, nil, "MarshalText", types.NewSignatureType(
			nil, nil, nil, nil, types.NewTuple(
				types.NewVar(token.NoPos, nil, "text",
					types.NewSlice(
						types.Universe.Lookup("byte").Type())),
				types.NewVar(token.NoPos, nil, "err", types.Universe.Lookup("error").Type())),
			false)),
	}, nil)
	textMarshalerInterface.Complete()

	return textMarshalerInterface
}

// Construct *types.Interface for interface json.Marshaler
//
//	type Marshaler interface {
//	    MarshalJSON() ([]byte, error)
//	}
func jsonMarshalerInterface() *types.Interface {
	textMarshalerInterface := types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, nil, "MarshalJSON", types.NewSignatureType(
			nil, nil, nil, nil, types.NewTuple(
				types.NewVar(token.NoPos, nil, "",
					types.NewSlice(
						types.Universe.Lookup("byte").Type())),
				types.NewVar(token.NoPos, nil, "", types.Universe.Lookup("error").Type())),
			false)),
	}, nil)
	textMarshalerInterface.Complete()

	return textMarshalerInterface
}

// Construct *types.Interface for interface encoding.TextAppender
//
//	type TextAppender interface {
//	    AppendText(b []byte) ([]byte, error)
//	}
func textAppenderInterface() *types.Interface {
	byteSlice := types.NewSlice(types.Universe.Lookup("byte").Type())
	textAppenderInterface := types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, nil, "AppendText", types.NewSignatureType(
			nil, nil, nil,
			types.NewTuple(types.NewVar(token.NoPos, nil, "b", byteSlice)),
			types.NewTuple(
				types.NewVar(token.NoPos, nil, "", byteSlice),
				types.NewVar(token.NoPos, nil, "", types.Universe.Lookup("error").Type())),
			false)),
	}, nil)
	textAppenderInterface.Complete()

	return textAppenderInterface
}

// Construct *types.Interface for the interfaces encoding.TextUnmarshaler and
// json.Unmarshaler
//
//	type TextUnmarshaler interface {
//	    UnmarshalText(text []byte) error
//	}
//
//	type Unmarshaler interface {
//	    UnmarshalJSON([]byte) error
//	}
func unmarshalerInterface(method string) *types.Interface {
	unmarshalerInterface := types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, nil, method, types.NewSignatureType(
			nil, nil, nil,
			types.NewTuple(types.NewVar(token.NoPos, nil, "", types.NewSlice(types.Universe.Lookup("byte").Type()))),
			types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Universe.Lookup("error").Type())),
			false)),
	}, nil)
	unmarshalerInterface.Complete()

	return unmarshalerInterface
}

// implementsJSONMarshalerTo reports, if t implements the interface
// encoding/json/v2.MarshalerTo. The interface can not be constructed with
// go/types, because this requires the type object of *jsontext.Encoder of the
// analyzed program. Therefore, the method is matched by name, signature and
// the package path of its parameter type.
//
//	type MarshalerTo interface {
//	    MarshalJSONTo(*jsontext.Encoder) error
//	}
func implementsJSONMarshalerTo(t types.Type) bool {
	return implementsJSONTextMethod(t, "MarshalJSONTo", "Encoder")
}

// implementsJSONTextMethod reports, if the method set of t contains the method
// with the signature `method(*jsontext.<typeName>) error` (e.g.
// `MarshalJSONTo(*jsontext.Encoder) error` or
// `UnmarshalJSONFrom(*jsontext.Decoder) error`).
func implementsJSONTextMethod(t types.Type, method string, typeName string) bool {
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, method)
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig := fn.Signature()
	if sig.Params().Len() != 1 || sig.Results().Len() != 1 {
		return false
	}
	if !types.Identical(sig.Results().At(0).Type(), types.Universe.Lookup("error").Type()) {
		return false
	}
	ptr, ok := sig.Params().At(0).Type().(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok {
		return false
	}
	obj2 := named.Obj()
	return obj2.Pkg() != nil && obj2.Pkg().Path() == "encoding/json/jsontext" && obj2.Name() == typeName
}
