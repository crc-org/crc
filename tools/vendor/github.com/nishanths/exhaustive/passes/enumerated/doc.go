// Package enumerated defines a static analysis that finds
// declarations of enumerated types and enumerated constants.
//
// # Enumerated types
//
// A type T is permitted to be an enumerated type if all of the
// following conditions are true.
//
//   - T is a [defined type].
//   - The underlying type of T is either a numeric or string type.
//   - The type definition does not specify type parameters.
//   - T is not a predeclared type.
//
// These examples show types that permitted and not permitted
// to be enumerated types:
//
//	type T0 int         // T0: permitted
//	type T1 int32       // T1: permitted
//	type T2 rune        // T2: permitted
//	type T3 string      // T3: permitted
//	type T4 T0          // T4: permitted
//	type T5 T4          // T5: permitted
//
//	type Q0 []int       // Q0: not permitted (underlying type []int is not a numeric or string type)
//	type S0[E any] int  // S0: not permitted (type definition specifies type parameters)
//	int                 // int: not permitted (int is a predeclared type)
//
// An enumerated type must have at least one enumerated constant
// of its type. Otherwise, the type is disregarded by the analysis.
//
// # Enumerated constants
//
// A declared constant whose type is a permitted enumerated type
// forms an enumerated constant of the type.
// An enumerated type and the constants of the type must be
// declared in the same [block] to be considered by the analysis.
// Constants declared using the blank identifier ("_") for their
// names are disregarded.
//
// In the following example, the type T0 is an enumerated type. The
// constants X0, X1, and X2 are enumerated constants of the type.
//
//	type T0 int
//
//	const (
//		X0 T0 = iota
//		X1
//		X2
//	)
//
// The enumerated constants of a given enumerated type may be
// declared across multiple [ConstDecl] productions.
// The value in the constant declaration may be specified using
// any constant expression permitted by the language (literal,
// iota, identifier denoting a constant, etc.).
// Multiple enumerated constants of a given enumerated type may
// have the same value.
//
// # Value sets
//
// The "value set" of an enumerated type T consists of the values of
// each enumerated constant of the type T.
//
// For example, the value set of the enumerated type T0 in the above
// code snippet consists of the values 0, 1, and 2, corresponding to
// the constants X0, X1, and X2.
//
// # Flags
//
// The synopsis of the flags is:
//
//	[-B] [-i] [-p]
//
// The flags are described below.
//
// -B:
// Disregard an enumerated constant if its value expression
// uses bitwise operators (& | ^ &^ << >>) or (recursively) contains
// identifiers denoting constants that do so.
//
// -i:
// Consider an enumerated constant only if its value expression
// uses the predeclared identifier iota or (recursively) contains
// identifiers denoting constants that do so.
//
// -p:
// Consider enumerated types and enumerated constants that are
// declared at top level only.
//
// # Bugs
//
// The behavior of flags -B and -i is not specified if the value
// expression contains calls to functions (e.g. len, cap, max).
//
// [block]: https://golang.org/ref/spec#Blocks
// [ConstDecl]: https://golang.org/ref/spec#Constant_declarations
// [defined type]: https://golang.org/ref/spec#Type_definitions
package enumerated
