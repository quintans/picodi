package picodi

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unsafe"
)

const (
	wireTagKey = "wire"
)

var (
	ErrProviderNotFound       = errors.New("no provider was found")
	ErrProviderAlreadyExists  = errors.New("provider already exists")
	ErrMultipleProvidersFound = errors.New("multiple providers were found")
	ErrCircularDependency     = errors.New("circular dependency")
)

// Named defines the type for the key for the map that groups all the same types, distinguished by name
type Named string

var (
	namedType = reflect.TypeOf(Named(""))
	errorType = reflect.TypeOf((*error)(nil)).Elem()
	cleanType = reflect.TypeOf((*Clean)(nil)).Elem()
)

type NamedProviders map[string]any

// AfterWirer is an interface for any implementation that wants to something after being wired.
type AfterWirer interface {
	AfterWire() (Clean, error)
}

type providerFunc func(dryRun bool) (any, Clean, error)
type Clean func()

type injector struct {
	provider  providerFunc
	instance  any
	resolved  bool // the singleton instance was already created
	resolving bool // used to detect circular dependencies
	transient bool
	typ       reflect.Type
}

// PicoDI is a tiny framework for Dependency Injection.
type PicoDI struct {
	namedInjectors map[string]*injector
	typeInjectors  map[reflect.Type]*injector
	// cleans holds the clean functions by creation order.
	// Since dependencies are created before their dependents, they are called in reverse order.
	cleans []Clean
}

// New creates a new PicoDI instance
func New() *PicoDI {
	return &PicoDI{
		namedInjectors: map[string]*injector{},
		typeInjectors:  map[reflect.Type]*injector{},
	}
}

func GetByType[T any](di *PicoDI) (T, error) {
	var zero T
	// reflect.TypeOf(zero) would be nil if T is an interface
	t := reflect.TypeOf((*T)(nil)).Elem()
	a, _, err := di.getByType(t, false)
	if err != nil {
		return zero, err
	}
	at, ok := a.(T)
	if !ok {
		return zero, fmt.Errorf("expected %s, got %T", t, a)
	}

	return at, nil
}

// Resolve returns the instance by name
func Resolve[T any](di *PicoDI, name string) (T, error) {
	var zero T
	a, _, err := di.getByName(name, false)
	if err != nil {
		return zero, err
	}
	at, ok := a.(T)
	if !ok {
		return zero, fmt.Errorf("expected %s, got %T", reflect.TypeOf((*T)(nil)).Elem(), a)
	}

	return at, nil
}

// NamedProvider register a provider.
//
//	This is used like:
//
//	type Foo struct { Bar string }
//	PicoDI.NamedProvider("foo", func () Foo {
//		return Foo{}
//	})
//
// or
//
//	PicoDI.NamedProvider("foo", Foo{})
//
// In both cases an entry is also created for the full type name. eg: `github.com/quintans/picodi/Foo`
// Registering with an empty name will only register with the full type name.
// If the returned value of the provider is to be wired, it must return a pointer or interface
func (di *PicoDI) NamedProvider(name string, provider any) error {
	if name == "" {
		return errors.New("name cannot be empty")
	}
	return di.namedProvider(name, provider, false)
}

func (di *PicoDI) NamedProviders(providers NamedProviders) error {
	for k, v := range providers {
		err := di.NamedProvider(k, v)
		if err != nil {
			return err
		}
	}

	return nil
}

func (di *PicoDI) NamedTransientProviders(providers NamedProviders) error {
	for k, v := range providers {
		err := di.NamedTransientProvider(k, v)
		if err != nil {
			return err
		}
	}

	return nil
}

func (di *PicoDI) Providers(providers ...any) error {
	for _, v := range providers {
		err := di.namedProvider("", v, false)
		if err != nil {
			return err
		}
	}

	return nil
}

func (di *PicoDI) TransientProviders(providers ...any) error {
	for _, v := range providers {
		err := di.namedProvider("", v, true)
		if err != nil {
			return err
		}
	}

	return nil
}

func (di *PicoDI) NamedTransientProvider(name string, provider any) error {
	if name == "" {
		return errors.New("name cannot be empty")
	}
	return di.namedProvider(name, provider, true)
}

// GetByType returns the instance by Type
func (di *PicoDI) GetByType(zero any) (any, error) {
	t := reflect.TypeOf(zero)
	if t == nil {
		return nil, errors.New("cannot get by type from an untyped nil")
	}
	instance, _, err := di.getByType(t, false)
	return instance, err
}

// Resolve returns the instance by name
func (di *PicoDI) Resolve(name string) (any, error) {
	instance, _, err := di.getByName(name, false)
	return instance, err
}

// Wire injects dependencies into the instance.
// Dependencies marked for wiring without name will be mapped to their type name.
// After wiring, if the passed value respects the "AfterWirer" interface, "AfterWire() error" will be called
// A clean function is also returned to do any cleaning, like database disconnecting
func (di *PicoDI) Wire(value any) error {
	return di.wire(value, false)
}

// DryRun checks if existing wiring is possible.
// It is the same as Wire() but without instantiating anything.
// This method should be used in unit testing to check if the wiring is correct.
// This way we avoid to boot the whole application just to check if we made some mistake.
func (di *PicoDI) DryRun(value any) error {
	return di.wire(value, true)
}

// Destroy calls all the registered clean functions and reset the PicoDI instance.
func (di *PicoDI) Destroy() {
	cleans := di.cleans
	di.cleans = nil
	di.namedInjectors = map[string]*injector{}
	di.typeInjectors = map[reflect.Type]*injector{}

	// dependents were registered after their dependencies, so they are cleaned first
	for i := len(cleans) - 1; i >= 0; i-- {
		cleans[i]()
	}
}

func (di *PicoDI) addClean(clean Clean) {
	if clean != nil {
		di.cleans = append(di.cleans, clean)
	}
}

// joinCleans returns a clean function that calls the supplied functions, in order, only once.
func joinCleans(cleans ...Clean) Clean {
	var fns []Clean
	for _, c := range cleans {
		if c != nil {
			fns = append(fns, c)
		}
	}
	if len(fns) == 0 {
		return nil
	}
	return func() {
		pending := fns
		fns = nil
		for _, c := range pending {
			c()
		}
	}
}

func isNilable(k reflect.Kind) bool {
	switch k {
	case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return true
	}
	return false
}

// valueFor converts the instance into a value that can be assigned to the target type.
// reflect.ValueOf() of a nil interface is not usable, so a typed zero value is returned in that case.
func valueFor(v any, target reflect.Type) (reflect.Value, error) {
	if v == nil {
		if !isNilable(target.Kind()) {
			return reflect.Value{}, fmt.Errorf("cannot use nil as %s", target)
		}
		return reflect.Zero(target), nil
	}
	val := reflect.ValueOf(v)
	if !val.Type().AssignableTo(target) {
		return reflect.Value{}, fmt.Errorf("cannot use %s as %s", val.Type(), target)
	}
	return val, nil
}

func (di *PicoDI) namedProvider(name string, provider any, transient bool) error {
	v := reflect.ValueOf(provider)
	if !v.IsValid() || v.Kind() == reflect.Func && v.IsNil() {
		return errors.New("provider cannot be nil")
	}
	t := v.Type()
	var tn reflect.Type
	var fn providerFunc
	if v.Kind() == reflect.Func {
		// validate function format. It should be `func(...any) any` or `func(...any) (any, error)`
		err := validateProviderFunc(t)
		if err != nil {
			return err
		}

		fn = func(dryRun bool) (any, Clean, error) {
			return di.funcInjection(v, dryRun)
		}
		tn = t.Out(0)
	} else {
		fn = func(_ bool) (any, Clean, error) {
			return provider, nil, nil
		}
		tn = t
	}

	inj := &injector{provider: fn, transient: transient, typ: tn}

	if name != "" {
		// name must be already registered
		v, ok := di.namedInjectors[name]
		if ok {
			return fmt.Errorf("name already registered for type %s: %w", v.typ, ErrProviderAlreadyExists)
		}
		di.namedInjectors[name] = inj
	} else {
		_, ok := di.typeInjectors[tn]
		if ok {
			return fmt.Errorf("type already registered: %s: %w", tn, ErrProviderAlreadyExists)
		}
		di.typeInjectors[tn] = inj
	}

	return nil
}

func validateProviderFunc(t reflect.Type) error {
	// must return 1, 2 or 3 results
	if t.NumOut() < 1 || t.NumOut() > 3 {
		return fmt.Errorf("invalid provider function '%s'. Must return at least 1 value. Optionally can also return a clean function and/or error", t)
	}
	// if we have 3 outputs, the last result must be an error
	if t.NumOut() == 3 {
		if !t.Out(2).AssignableTo(errorType) {
			return fmt.Errorf("invalid provider function '%s'. Third return value must be an error", t)
		}
		if !t.Out(1).AssignableTo(cleanType) {
			return fmt.Errorf("invalid provider function '%s'. Second return value must be '%s'", t, cleanType)
		}
		return nil
	}
	if t.NumOut() == 2 {
		o := t.Out(1)
		if !o.AssignableTo(cleanType) && !o.AssignableTo(errorType) {
			return fmt.Errorf("invalid provider function '%s'. Second return value must be an error or '%s'", t, cleanType)
		}
		return nil
	}

	return nil
}

func (di *PicoDI) funcInjection(provider reflect.Value, dryRun bool) (v any, c Clean, err error) {
	t := provider.Type()
	argc := t.NumIn()
	argv := make([]reflect.Value, argc)
	// clean functions of the dependencies owned by this call (transients)
	var cleans []Clean

	defer func() {
		if err != nil {
			if clean := joinCleans(cleans...); clean != nil {
				clean()
			}
		}
	}()
	for i := 0; i < argc; i++ {
		at := t.In(i)
		if at.Kind() == reflect.Map && at.Key() == namedType {
			valueType := at.Elem()
			// create map
			aMap := reflect.MakeMapWithSize(at, 0)
			// find all named type
			for name, inj := range di.namedInjectors {
				// implements an interface or it is of same type
				if valueType.Kind() == reflect.Interface && inj.typ.Implements(valueType) || inj.typ == valueType {
					v, clean, err := di.getByName(name, dryRun)
					if err != nil {
						return nil, nil, err
					}
					if clean != nil {
						cleans = append(cleans, clean)
					}
					val, err := valueFor(v, valueType)
					if err != nil {
						return nil, nil, fmt.Errorf("provider named '%s': %w", name, err)
					}

					aMap.SetMapIndex(reflect.ValueOf(Named(name)), val)
				}
			}
			if aMap.Len() == 0 {
				return nil, nil, fmt.Errorf("%w: for named type %s", ErrProviderNotFound, valueType)
			}

			argv[i] = aMap
		} else {
			arg, clean, err := di.getByType(at, dryRun)
			if err != nil {
				return nil, nil, err
			}
			if clean != nil {
				cleans = append(cleans, clean)
			}
			argv[i], err = valueFor(arg, at)
			if err != nil {
				return nil, nil, err
			}
		}
	}

	if dryRun {
		if t.NumOut() == 0 {
			return nil, nil, nil
		}
		return reflect.Zero(t.Out(0)).Interface(), nil, nil
	}

	results := provider.Call(argv)

	// wiring function without results
	if len(results) == 0 {
		return nil, joinCleans(cleans...), nil
	}

	value := results[0].Interface()

	var clean Clean
	for _, r := range results[1:] {
		isNil := isNilable(r.Kind()) && r.IsNil()
		switch {
		case r.Type().Implements(errorType):
			if !isNil {
				return nil, nil, r.Interface().(error)
			}
		case r.Type().AssignableTo(cleanType):
			// the clean function may be declared as a plain 'func()'
			if !isNil {
				clean = r.Convert(cleanType).Interface().(Clean)
			}
		}
	}

	// the dependent is cleaned before its dependencies
	return value, joinCleans(append([]Clean{clean}, cleans...)...), nil
}

func (di *PicoDI) getByName(name string, dryRun bool) (any, Clean, error) {
	inj, ok := di.namedInjectors[name]
	if !ok {
		return nil, nil, fmt.Errorf("%w: for name '%s'", ErrProviderNotFound, name)
	}

	return di.get(inj, dryRun)
}

func (di *PicoDI) getByType(t reflect.Type, dryRun bool) (any, Clean, error) {
	if t.Kind() == reflect.Interface {
		// collects all the instances that respect the interface
		matches := []*injector{}
		for _, v := range di.typeInjectors {
			if v.typ.Implements(t) {
				matches = append(matches, v)
			}
		}
		if len(matches) == 1 {
			return di.get(matches[0], dryRun)
		}
		if len(matches) > 1 {
			return nil, nil, fmt.Errorf("%w: for interface type %s", ErrMultipleProvidersFound, t)
		}
		return nil, nil, fmt.Errorf("%w: for interface type %s", ErrProviderNotFound, t)
	}

	inj, ok := di.typeInjectors[t]
	if !ok {
		return nil, nil, fmt.Errorf("%w: for type %s", ErrProviderNotFound, t)
	}

	return di.get(inj, dryRun)
}

func (di *PicoDI) get(inj *injector, dryRun bool) (any, Clean, error) {
	if inj.resolving {
		return nil, nil, fmt.Errorf("%w: for type %s", ErrCircularDependency, inj.typ)
	}

	if inj.transient || dryRun {
		inj.resolving = true
		defer func() { inj.resolving = false }()

		// the clean function of a transient is owned by whoever asked for it
		return di.instantiateAndWire(inj, dryRun)
	}

	if !inj.resolved {
		inj.resolving = true
		defer func() { inj.resolving = false }()

		instance, clean, err := di.instantiateAndWire(inj, dryRun)
		if err != nil {
			return nil, nil, err
		}
		inj.instance = instance
		inj.resolved = true
		// singletons are shared, so they are only cleaned on Destroy()
		di.addClean(clean)
	}

	return inj.instance, nil, nil
}

func (di *PicoDI) instantiateAndWire(inj *injector, dryRun bool) (any, Clean, error) {
	v, clean1, err := inj.provider(dryRun)
	if err != nil {
		return nil, nil, err
	}

	if dryRun {
		// nothing is instantiated in a dry run, so we rely on the declared type to check the wiring of the fields
		st := inj.typ
		if st.Kind() == reflect.Pointer {
			st = st.Elem()
		}
		if st.Kind() == reflect.Struct {
			_, err = di.wireFields(reflect.New(st), true)
		}
		return v, nil, err
	}

	var clean2 Clean
	val := reflect.ValueOf(v)
	switch val.Kind() {
	case reflect.Pointer:
		if !val.IsNil() && val.Elem().Kind() == reflect.Struct {
			clean2, err = di.wireFields(val, false)
		}
	case reflect.Struct:
		// a struct value is not addressable, so we wire a copy and return that copy
		ptr := reflect.New(val.Type())
		ptr.Elem().Set(val)
		clean2, err = di.wireFields(ptr, false)
		v = ptr.Elem().Interface()
	}
	if err != nil {
		if clean1 != nil {
			clean1()
		}
		return nil, nil, err
	}

	return v, joinCleans(clean2, clean1), nil
}

func (di *PicoDI) wire(value any, dryRun bool) error {
	val := reflect.ValueOf(value)
	t := val.Kind()
	if t != reflect.Interface && t != reflect.Pointer && t != reflect.Func {
		// the first wiring must be valid
		return fmt.Errorf("the wiring must be an 'interface', 'pointer' or 'func (...any) [error]': %#v", value)
	}

	if t == reflect.Func {
		err := validateWireFunc(val.Type())
		if err != nil {
			return err
		}
		result, clean, err := di.funcInjection(val, dryRun)
		if err != nil {
			return err
		}
		// the only possible result of a wire function is an error
		if e, ok := result.(error); ok && e != nil {
			if clean != nil {
				clean()
			}
			return e
		}
		di.addClean(clean)
		return nil
	}

	if val.IsNil() {
		return fmt.Errorf("the wiring target cannot be nil: %#v", value)
	}

	clean, err := di.wireFields(val, dryRun)
	if err != nil {
		return err
	}
	di.addClean(clean)
	return nil
}

func validateWireFunc(t reflect.Type) error {
	// must have 1 or more arguments
	if t.NumIn() == 0 {
		return fmt.Errorf("invalid wire function '%s'. Must have 1 or more inputs", t)
	}
	// must return 0 or 1 results
	if t.NumOut() > 1 {
		return fmt.Errorf("invalid wire function '%s'. It should have no return or only return error", t)
	}
	// if return exists, it must be an error
	if t.NumOut() == 1 {
		if t.Out(0) != errorType {
			return fmt.Errorf("invalid wire function '%s'. Return value must be an error", t)
		}
	}

	return nil
}

// wireFields injects the dependencies into the tagged fields of the struct pointed by val.
// In a dry run the dependencies are only checked: no field is set and AfterWire() is not called.
func (di *PicoDI) wireFields(val reflect.Value, dryRun bool) (c Clean, err error) {
	if val.Kind() != reflect.Pointer || val.IsNil() {
		return nil, nil
	}
	// gets the inner struct
	s := val.Elem()
	t := s.Type()
	if t.Kind() != reflect.Struct {
		return nil, nil
	}

	// clean functions of the dependencies owned by this struct (transients)
	var cleans []Clean

	defer func() {
		if err != nil {
			if clean := joinCleans(cleans...); clean != nil {
				clean()
			}
		}
	}()

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)

		name, ok := f.Tag.Lookup(wireTagKey)
		if !ok {
			continue
		}

		var v any
		var clean Clean
		var err error
		if name == "" {
			v, clean, err = di.getByType(f.Type, dryRun)
		} else {
			v, clean, err = di.getByName(name, dryRun)
		}
		if err != nil {
			return nil, err
		}

		if clean != nil {
			cleans = append(cleans, clean)
		}

		value, err := valueFor(v, f.Type)
		if err != nil {
			return nil, fmt.Errorf("wiring field %s.%s: %w", t, f.Name, err)
		}

		if dryRun {
			continue
		}

		var fieldValue = s.Field(i)
		if fieldValue.CanSet() {
			fieldValue.Set(value)
		} else if method := val.MethodByName("Set" + strings.Title(f.Name)); method.IsValid() {
			// Setter defined for the pointer
			method.Call([]reflect.Value{value})
		} else {
			// Cheat: writting to unexported fields
			fld := reflect.NewAt(fieldValue.Type(), unsafe.Pointer(fieldValue.UnsafeAddr())).Elem()
			fld.Set(value)
		}
	}

	if dryRun {
		return nil, nil
	}

	var clean Clean
	if aw, ok := val.Interface().(AfterWirer); ok {
		clean, err = aw.AfterWire()
		if err != nil {
			return nil, err
		}
	}

	// the dependent is cleaned before its dependencies
	return joinCleans(append([]Clean{clean}, cleans...)...), nil
}
