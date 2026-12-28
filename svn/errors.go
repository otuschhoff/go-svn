package svn

import (
	"math"
	"reflect"
	"strconv"
)

//go:generate go run ./internal/generrors -header ../testdata/svn_error_codes.h -output errors_codes.go

// Code is an Apache Subversion or APR error number. It is itself an error, so a bare
// Code can be returned and matched with errors.Is.
type Code int32

const (
	maxErrorChainDepth        = 64
	maxShallowValueFieldDepth = 16
	maxOpaqueClosureVisits    = 256
	fnvOffset64               = 14695981039346656037
	fnvPrime64                = 1099511628211
	errorDecimalBase          = 10
)

// Well-known APR/Subversion error codes not present in the generated table.
const (
	ErrAPRNoEnt                 Code = 2      // APR_ENOENT (POSIX ENOENT)
	ErrAPRExist                 Code = 17     // APR_EEXIST (POSIX EEXIST)
	ErrWCDifferentStorePristine Code = 155042 // SVN_ERR_WC_INCOMPATIBLE_SETTINGS

	// ErrExternalsProcessingMessage matches Apache Subversion's E205011 summary
	// message emitted when one or more externals fail during update/checkout/export.
	ErrExternalsProcessingMessage = "Failure occurred processing one or more externals definitions"
)

func (code Code) String() string {
	if definition, ok := errorDefinitions[code]; ok {
		return definition.name
	}
	return "SVN_ERR_" + strconv.FormatInt(int64(code), errorDecimalBase)
}

func (code Code) Error() string {
	if definition, ok := errorDefinitions[code]; ok {
		return definition.message
	}
	return code.String()
}

// DefaultMessage returns the message Subversion associates with code.
func (code Code) DefaultMessage() string { return code.Error() }

// Error is a Subversion error: a code, an optional message replacing the default one,
// and an optional cause.
type Error struct {
	Code    Code
	Message string
	Child   error
}

func isNilError(err error) bool {
	if err == nil {
		return true
	}
	switch e := any(err).(type) {
	case Code:
		return false
	case *Error:
		return e == nil
	default:
		switch rv := reflect.ValueOf(err); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
		case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
			return rv.IsNil()
		default:
			return false
		}
	}
}

// NewError returns an Error without a cause. An empty message selects the default for code.
func NewError(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Wrap returns an Error caused by child, or nil when child is nil or a typed-nil error.
func Wrap(code Code, message string, child error) error {
	if isNilError(child) {
		return nil
	}
	return &Error{Code: code, Message: message, Child: child}
}

// Trace adds an Error with the code of the first *Error or bare Code in the chain of err
// and its default message. Nil/typed-nil errors return nil; errors without a Subversion
// code are returned unchanged.
func Trace(err error) error {
	if isNilError(err) {
		return nil
	}
	if code, ok := ErrorCode(err); ok {
		return &Error{Code: code, Child: err}
	}
	return err
}

func (err *Error) Error() string {
	if err == nil {
		return "<nil>"
	}
	current := err
	for range maxErrorChainDepth {
		if current.Message != "" {
			return current.Message
		}
		if def := current.Code.DefaultMessage(); def != "" {
			return def
		}
		if isNilError(current.Child) {
			return ""
		}
		next, ok := any(current.Child).(*Error)
		if !ok {
			return current.Child.Error()
		}
		if next == nil {
			return "<nil>"
		}
		current = next
	}
	return err.Code.String()
}

func (err *Error) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Child
}

// Is matches a Code or an *Error with the same code, regardless of message and cause.
func (err *Error) Is(target error) bool {
	if err == nil || target == nil {
		return false
	}
	switch target := target.(type) {
	case Code:
		return err.Code == target
	case *Error:
		return target != nil && err.Code == target.Code
	default:
		return false
	}
}

type errorDefinition struct {
	name    string
	message string
}

// ErrorCode returns the code of the first non-nil *Error in the depth-first,
// left-to-right error tree of err, or else of the first bare Code. The result
// is false when there is neither. Typed-nil errors anywhere inside wrappers or
// joins are skipped without invoking their methods, repeated nodes on cycles or
// branching DAGs are visited at most once without panicking on non-comparable
// error types, and recursion depth is bounded to maxErrorChainDepth while wide
// joins still visit every distinct sibling.
func ErrorCode(err error) (Code, bool) {
	switch e := any(err).(type) {
	case nil:
		return 0, false
	case *Error:
		if e == nil {
			return 0, false
		}
		return e.Code, true
	case Code:
		return e, true
	}
	var state errorCodeWalkState
	if code, ok := state.walk(err, 0, opaqueNone, nil); ok {
		return code, true
	}
	return state.bareCode, state.foundBare
}

type opaquePhase uint8

const (
	opaqueNone opaquePhase = iota
	opaqueAncestor
	opaqueBranched
)

type errorCodeWalkState struct {
	bareCode         Code
	foundBare        bool
	visited          map[any]int
	visitedUnkeyable map[unkeyableBucketKey][]unkeyableVisit
}

type refErrorKey struct {
	typ      reflect.Type
	ptr      uintptr
	length   int
	capacity int
}

type unkeyableBucketKey struct {
	typ  reflect.Type
	hash uint64
}

type unkeyableVisit struct {
	rv       reflect.Value
	minDepth int
}

func errorVisitKey(err error) (any, bool) {
	rv := reflect.ValueOf(err)
	if !rv.IsValid() {
		return nil, false
	}
	// Require reflexive equality so comparable error values containing NaN
	// (where rv.Equal(rv) is false and map lookups never match) fall back to
	// shallow-value memoization instead of missing map lookups.
	if rv.Comparable() {
		if rv.Equal(rv) { //nolint:gocritic // intentional reflexive check to exclude NaN-containing values
			return err, true
		}
		return nil, false
	}
	switch rv.Kind() { //nolint:exhaustive // only non-comparable reference kinds have stable pointer identities
	case reflect.Slice:
		return refErrorKey{typ: rv.Type(), ptr: rv.Pointer(), length: rv.Len(), capacity: rv.Cap()}, true
	case reflect.Map:
		return refErrorKey{typ: rv.Type(), ptr: rv.Pointer()}, true
	default:
		return nil, false
	}
}

func (s *errorCodeWalkState) markVisitedKey(key any, depth int) bool {
	if s.visited == nil {
		s.visited = make(map[any]int)
	}
	if prevDepth, seen := s.visited[key]; seen && prevDepth <= depth {
		return true
	}
	s.visited[key] = depth
	return false
}

// enterUnkeyable memoizes identifiable unkeyable/NaN errors by shallow bitwise
// identity and minimum visited depth (preventing both cycles and exponential
// DAG re-expansion while preserving shallower revisits). Errors containing
// non-nil func closures cannot be compared by code pointer; they defer
// allocating a visit budget until after branching beneath an opaque ancestor so
// independent sibling subtrees under a closure-valued ancestor do not exhaust
// each other's budget while cyclic closure subtrees remain bounded.
func (s *errorCodeWalkState) enterUnkeyable(err error, depth int, phase opaquePhase, opaqueBudget *int) (opaquePhase, *int, bool) {
	rv := reflect.ValueOf(err)
	if hash, identifiable := hashShallowValue(rv, 0); identifiable {
		return phase, opaqueBudget, s.recordUnkeyableVisit(rv, hash, depth)
	}
	if phase != opaqueBranched {
		return opaqueAncestor, opaqueBudget, true
	}
	if opaqueBudget == nil {
		b := maxOpaqueClosureVisits
		opaqueBudget = &b
	}
	if *opaqueBudget <= 0 {
		return phase, opaqueBudget, false
	}
	*opaqueBudget--
	return phase, opaqueBudget, true
}

func (s *errorCodeWalkState) recordUnkeyableVisit(rv reflect.Value, hash uint64, depth int) bool {
	bucketKey := unkeyableBucketKey{typ: rv.Type(), hash: hash}
	if s.visitedUnkeyable == nil {
		s.visitedUnkeyable = make(map[unkeyableBucketKey][]unkeyableVisit)
	}
	bucket := s.visitedUnkeyable[bucketKey]
	for i := range bucket {
		if sameShallowValue(rv, bucket[i].rv, 0) {
			if bucket[i].minDepth <= depth {
				return false
			}
			bucket[i].minDepth = depth
			return true
		}
	}
	s.visitedUnkeyable[bucketKey] = append(bucket, unkeyableVisit{rv: rv, minDepth: depth})
	return true
}

func fnvMixUint64(h, v uint64) uint64 {
	return (h ^ v) * fnvPrime64
}

func hashShallowValue(v reflect.Value, depth int) (uint64, bool) {
	if depth >= maxShallowValueFieldDepth || !v.IsValid() {
		return 0, false
	}
	h := fnvMixUint64(fnvOffset64, uint64(v.Kind()))
	switch v.Kind() {
	case reflect.Bool:
		if v.Bool() {
			return fnvMixUint64(h, 1), true
		}
		return fnvMixUint64(h, 0), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fnvMixUint64(h, uint64(v.Int())), true //nolint:gosec // bit-preserving hash mix
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return fnvMixUint64(h, v.Uint()), true
	case reflect.String:
		return hashShallowString(h, v.String()), true
	case reflect.Float32:
		return fnvMixUint64(h, uint64(math.Float32bits(float32(v.Float())))), true
	case reflect.Float64:
		return fnvMixUint64(h, math.Float64bits(v.Float())), true
	case reflect.Complex64, reflect.Complex128:
		return hashComplexBits(h, v), true
	case reflect.Slice:
		h = fnvMixUint64(h, uint64(v.Pointer()))
		h = fnvMixUint64(h, uint64(v.Len()))          //nolint:gosec // non-negative slice length
		return fnvMixUint64(h, uint64(v.Cap())), true //nolint:gosec // non-negative slice capacity
	case reflect.Map, reflect.Chan, reflect.Pointer, reflect.UnsafePointer:
		return fnvMixUint64(h, uint64(v.Pointer())), true
	case reflect.Func:
		// reflect.Value.Pointer returns code address, not closure state; only
		// nil functions have reliable identity.
		if v.IsNil() {
			return h, true
		}
		return 0, false
	case reflect.Interface:
		return hashShallowInterface(h, v, depth)
	case reflect.Struct:
		return hashShallowStruct(h, v, depth)
	case reflect.Array:
		return hashShallowArray(h, v, depth)
	case reflect.Invalid:
		return 0, false
	}
	return 0, false
}

func hashShallowString(h uint64, s string) uint64 {
	h = fnvMixUint64(h, uint64(len(s)))
	for i := range len(s) {
		h = fnvMixUint64(h, uint64(s[i]))
	}
	return h
}

func hashComplexBits(h uint64, v reflect.Value) uint64 {
	if v.Kind() == reflect.Complex64 {
		c := complex64(v.Complex())
		h = fnvMixUint64(h, uint64(math.Float32bits(real(c))))
		return fnvMixUint64(h, uint64(math.Float32bits(imag(c))))
	}
	c := v.Complex()
	h = fnvMixUint64(h, math.Float64bits(real(c)))
	return fnvMixUint64(h, math.Float64bits(imag(c)))
}

func hashShallowInterface(h uint64, v reflect.Value, depth int) (uint64, bool) {
	if v.IsNil() {
		return h, true
	}
	eh, ok := hashShallowValue(v.Elem(), depth+1)
	if !ok {
		return 0, false
	}
	return fnvMixUint64(h, eh), true
}

func hashShallowStruct(h uint64, v reflect.Value, depth int) (uint64, bool) {
	for _, fv := range v.Fields() {
		fh, ok := hashShallowValue(fv, depth+1)
		if !ok {
			return 0, false
		}
		h = fnvMixUint64(h, fh)
	}
	return h, true
}

func hashShallowArray(h uint64, v reflect.Value, depth int) (uint64, bool) {
	for i := range v.Len() {
		eh, ok := hashShallowValue(v.Index(i), depth+1)
		if !ok {
			return 0, false
		}
		h = fnvMixUint64(h, eh)
	}
	return h, true
}

func sameShallowValue(a, b reflect.Value, depth int) bool {
	if depth >= maxShallowValueFieldDepth || !a.IsValid() || !b.IsValid() || a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Bool:
		return a.Bool() == b.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return a.Int() == b.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return a.Uint() == b.Uint()
	case reflect.String:
		return a.String() == b.String()
	case reflect.Float32:
		return math.Float32bits(float32(a.Float())) == math.Float32bits(float32(b.Float()))
	case reflect.Float64:
		return math.Float64bits(a.Float()) == math.Float64bits(b.Float())
	case reflect.Complex64, reflect.Complex128:
		return sameComplexBits(a, b)
	case reflect.Slice:
		return a.Pointer() == b.Pointer() && a.Len() == b.Len() && a.Cap() == b.Cap()
	case reflect.Map, reflect.Chan, reflect.Pointer, reflect.UnsafePointer:
		return a.Pointer() == b.Pointer()
	case reflect.Func:
		// Distinct closures share a code pointer; never conflate non-nil funcs.
		return a.IsNil() && b.IsNil()
	case reflect.Interface:
		return sameShallowInterface(a, b, depth)
	case reflect.Struct:
		return sameShallowStruct(a, b, depth)
	case reflect.Array:
		return sameShallowArray(a, b, depth)
	case reflect.Invalid:
		return false
	}
	return false
}

func sameComplexBits(a, b reflect.Value) bool {
	if a.Kind() == reflect.Complex64 {
		ca, cb := complex64(a.Complex()), complex64(b.Complex())
		return math.Float32bits(real(ca)) == math.Float32bits(real(cb)) && math.Float32bits(imag(ca)) == math.Float32bits(imag(cb))
	}
	ca, cb := a.Complex(), b.Complex()
	return math.Float64bits(real(ca)) == math.Float64bits(real(cb)) && math.Float64bits(imag(ca)) == math.Float64bits(imag(cb))
}

func sameShallowInterface(a, b reflect.Value, depth int) bool {
	if a.IsNil() || b.IsNil() {
		return a.IsNil() == b.IsNil()
	}
	return sameShallowValue(a.Elem(), b.Elem(), depth+1)
}

func sameShallowStruct(a, b reflect.Value, depth int) bool {
	for i := range a.NumField() {
		if !sameShallowValue(a.Field(i), b.Field(i), depth+1) {
			return false
		}
	}
	return true
}

func sameShallowArray(a, b reflect.Value, depth int) bool {
	for i := range a.Len() {
		if !sameShallowValue(a.Index(i), b.Index(i), depth+1) {
			return false
		}
	}
	return true
}

func (s *errorCodeWalkState) walk(err error, depth int, phase opaquePhase, opaqueBudget *int) (Code, bool) {
	if depth >= maxErrorChainDepth || isNilError(err) {
		return 0, false
	}
	key, keyable := errorVisitKey(err)
	if !keyable {
		var ok bool
		phase, opaqueBudget, ok = s.enterUnkeyable(err, depth, phase, opaqueBudget)
		if !ok {
			return 0, false
		}
	} else if s.visited != nil && s.markVisitedKey(key, depth) {
		return 0, false
	}
	if code, matched := matchErrorCodeNode(err, &s.bareCode, &s.foundBare); matched {
		return code, true
	}
	return s.walkChildren(err, key, keyable, depth, phase, opaqueBudget)
}

func (s *errorCodeWalkState) walkChildren(err error, key any, keyable bool, depth int, phase opaquePhase, opaqueBudget *int) (Code, bool) {
	switch u := any(err).(type) {
	case interface{ Unwrap() error }:
		if keyable && depth > 0 && s.visited == nil {
			s.markVisitedKey(key, depth)
		}
		return s.walk(u.Unwrap(), depth+1, phase, opaqueBudget)
	case interface{ Unwrap() []error }:
		if keyable && s.visited == nil {
			s.markVisitedKey(key, depth)
		}
		childPhase := phase
		if childPhase == opaqueAncestor {
			childPhase = opaqueBranched
		}
		for _, child := range u.Unwrap() {
			if code, matched := s.walk(child, depth+1, childPhase, opaqueBudget); matched {
				return code, true
			}
		}
	}
	return 0, false
}

func matchErrorCodeNode(err error, bareCode *Code, foundBare *bool) (Code, bool) {
	switch e := any(err).(type) {
	case *Error:
		if e != nil {
			return e.Code, true
		}
		return 0, false
	case Code:
		if !*foundBare {
			*bareCode = e
			*foundBare = true
		}
		return 0, false
	}
	asErr, ok := any(err).(interface{ As(any) bool })
	if !ok {
		return 0, false
	}
	var target *Error
	if asErr.As(&target) && target != nil {
		return target.Code, true
	}
	if !*foundBare {
		var targetCode Code
		if asErr.As(&targetCode) {
			*bareCode = targetCode
			*foundBare = true
		}
	}
	return 0, false
}
