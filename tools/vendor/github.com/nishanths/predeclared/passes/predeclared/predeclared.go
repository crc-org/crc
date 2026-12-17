// Package predeclared provides a static analysis that finds
// declarations in Go source code that shadow any of Go's
// predeclared identifiers.
//
// The list of predeclared identifiers can be found in the language
// specification.
//
//	https://golang.org/ref/spec#Predeclared_identifiers
//
// # Flags
//
// The analysis may be configured with flags. The synopsis is:
//
//	[-pkglevel] [-q] [-ignore string] [-mode string]
//
// The flags are described below.
//
// The -mode flag specifies the categories of issues that the
// analysis should report. The argument is a string containing one
// or more of the following letters. The default argument is the
// string "s".
//
//	d    identifier in declaration has the same name as a predeclared identifier
//	s    declaration shadows a predeclared identifier
//
// Note that shadowing necessarily implies that the identifier in
// the declaration has the same name as the predeclared identifier
// being shadowed.
// The declarations reported for mode 's' are a subset of the
// declarations reported for mode 'd'.
//
// By default, every declaration (except those described in the
// documentation for the -q flag) is analyzed.
// The -pkglevel flag restricts the analysis to identifiers whose scope
// is either the package block or the file block.
// The -q flag extends the analysis to field declarations and method
// names in method declarations and interface types. This is applicable
// if the -mode argument includes 'd'.
//
// The -ignore flag specifies a comma-separated list of predeclared
// identifier names for which the analysis will not report issues.
// For example, given the following argument, the analysis will
// not report issues for the predeclared identifiers new, min, and
// max. The default argument is an empty string.
//
//	-ignore "new,min,max"
package predeclared

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Note: Any identifier that will be declared in the file block due to a
// dot-imported package will start with an uppercase letter[1]. On the
// other hand, all predeclared identifiers currently start with a
// lowercase letter. Therefore it is currently not necessary to check
// identifiers declared due to dot-imported packages.
//
// [1] Go spec, section Import declarations: "If an explicit period (.)
// appears instead of a name, all the package's exported identifiers
// ...", and section Exported identifiers: "the first character of the
// identifier's name is a Unicode uppercase letter".

var (
	fModes    = modeSet{shadow}
	fIgnore   = ""
	fPkgLevel = false
	fField    = false
)

func resetFlags() {
	fModes = modeSet{shadow}
	fIgnore = ""
	fPkgLevel = false
	fField = false
}

func init() {
	Analyzer.Flags.Var(&fModes, "mode", "select the categories of issues to report, subset of the letters in \"ds\"")
	Analyzer.Flags.StringVar(&fIgnore, "ignore", fIgnore, "ignore these predeclared identifiers, comma-separated list")
	Analyzer.Flags.BoolVar(&fPkgLevel, "pkglevel", fPkgLevel, "only analyze identifiers whose scope is package block or file block")
	Analyzer.Flags.BoolVar(&fField, "q", fField, "analyze fields and method names")
}

var Analyzer = &analysis.Analyzer{
	Name: "predeclared",
	Doc:  "find declarations that shadow Go's predeclared identifiers",
	Run:  run,
}

var predeclaredNames = func() map[string]struct{} {
	// Per go/types documentation, the types.Universe scope
	// contains all predeclared objects of Go.
	result := make(map[string]struct{})
	for _, name := range types.Universe.Names() {
		result[name] = struct{}{}
	}
	return result
}()

// modeSet represents a set of mode values.
// It also implements flag.Value.
type modeSet []mode

func (m *modeSet) String() string {
	var buf strings.Builder
	for _, v := range *m {
		buf.WriteRune(rune(v))
	}
	return buf.String()
}

func (m *modeSet) Set(arg string) error {
	if arg == "" {
		return errors.New("empty string")
	}
	for _, letter := range arg {
		switch v := mode(letter); v {
		case declare, shadow:
			if !slices.Contains(*m, v) {
				*m = append(*m, v)
			}
		default:
			return fmt.Errorf("invalid letter %c", v)
		}
	}
	slices.Sort(*m)
	return nil
}

type mode rune

const (
	declare mode = 'd'
	shadow  mode = 's'
)

func modeMessage(m mode) string {
	switch m {
	case declare:
		return "same name as predeclared identifier"
	case shadow:
		return "shadows predeclared identifier"
	default:
		panic(fmt.Sprintf("internal error: unknown mode %v", m))
	}
}

func run(pass *analysis.Pass) (any, error) {
	ignore := make(map[string]struct{})
	if fIgnore != "" {
		for name := range strings.SplitSeq(fIgnore, ",") {
			ignore[strings.TrimSpace(name)] = struct{}{}
		}
	}

	cfg := config{
		modes:        fModes,
		topLevelOnly: fPkgLevel,
		checkFields:  fField,
		ignore:       ignore,
	}

	for _, file := range pass.Files {
		check(pass, &cfg, file)
	}
	return nil, nil
}

type config struct {
	modes        []mode
	topLevelOnly bool
	checkFields  bool // whether to check fields and methods
	ignore       map[string]struct{}
}

func shadowsPredeclared(obj types.Object) bool {
	u := types.Universe.Lookup(obj.Name())
	if u == nil {
		return false
	}

	var c types.Object
	s := obj.Parent()

	for {
		_, c = s.LookupParent(obj.Name(), obj.Pos())
		if obj != c || s == nil {
			break
		}
		s = s.Parent()
	}

	return c == u
}

func check(pass *analysis.Pass, cfg *config, file *ast.File) {
	// Report an object (by position and name) at most once per mode.
	//
	// This can happen in practice when handling implicitly declared
	// objects, such as those in type switch case clauses.
	// For instance, in the type switch case clauses scenario, there
	// might be multiple, distinct (different pointer value)
	// types.Object values, one for each case clause, but the obj.Pos()
	// values and obj.Name() values are the same.
	type reportedKey struct {
		pos  token.Pos
		name string
	}

	reported := make(map[mode]map[reportedKey]bool)
	for _, mode := range cfg.modes {
		reported[mode] = make(map[reportedKey]bool)
	}

	reportAtMostOnce := func(mode mode, pos token.Pos, name string) {
		if reported[mode][reportedKey{pos, name}] {
			return
		}
		pass.Reportf(pos, "%s: %s", name, modeMessage(mode))
		reported[mode][reportedKey{pos, name}] = true
	}

	for n := range ast.Preorder(file) {
		switch x := n.(type) {
		case *ast.Ident:
			if obj, _ := pass.TypesInfo.Defs[x]; obj != nil {
				handleObject(obj, cfg, reportAtMostOnce)
			}

		// Note: not necessary to handle *ast.Field here.
		// The objects for *ast.Field nodes in the Implicits map
		// represent unnamed function parameters or results.
		case *ast.ImportSpec, *ast.CaseClause:
			if obj, _ := pass.TypesInfo.Implicits[x]; obj != nil {
				handleObject(obj, cfg, reportAtMostOnce)
			}
		}
	}
}

func isTopLevel(obj types.Object) bool {
	switch obj := obj.(type) {
	case *types.PkgName:
		// package name of imported package
		return obj.Name() != "."
	default:
		// e.g. constant, type, variable, function (but not method) declaration
		return isPkgLevel(obj)
	}
}

func isPkgLevel(obj types.Object) bool {
	return obj.Pkg() != nil && obj.Pkg().Scope().Lookup(obj.Name()) == obj
}

func handleObject(obj types.Object, cfg *config, report func(mode, token.Pos, string)) {
	if _, ok := cfg.ignore[obj.Name()]; ok {
		return
	}

	if _, ok := predeclaredNames[obj.Name()]; !ok {
		return
	}

	if cfg.topLevelOnly && !isTopLevel(obj) {
		return
	}

	for _, mode := range cfg.modes {
		switch mode {
		case declare:
			switch obj := obj.(type) {
			case *types.Var:
				if obj.IsField() && !cfg.checkFields {
					continue
				}
			case *types.Func:
				// The result of Recv() is non-nil for concrete methods
				// and abstract (interface) methods.
				if obj.Signature().Recv() != nil && !cfg.checkFields {
					continue
				}
			}
		case shadow:
			switch obj := obj.(type) {
			case *types.Label:
				// Labels cannot not shadow the predeclared identifiers
				// (or any identifier, for that matter).
				// Go spec: "In contrast to other identifiers, labels are
				// not block scoped and do not conflict with identifiers
				// that are not labels."
				continue
			case *types.Var:
				if obj.IsField() {
					continue
				}
			case *types.Func:
				if obj.Signature().Recv() != nil {
					continue
				}
			}
			if !shadowsPredeclared(obj) {
				continue
			}
		}
		report(mode, obj.Pos(), obj.Name())
	}
}
