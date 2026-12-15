package flags

import (
	"fmt"
	"math"
	"reflect"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/durationpb"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

var durationType = reflect.TypeFor[time.Duration]()

// kindOf names the kind a flag of type t has on the wire, or is "" for a
// type no flag can have.
func kindOf(t reflect.Type) string {
	switch {
	case t == durationType:
		return "duration"
	case t.Kind() == reflect.Bool:
		return "bool"
	case t.Kind() == reflect.String:
		return "string"
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		return "int"
	case t.Kind() == reflect.Float32, t.Kind() == reflect.Float64:
		return "float"
	}
	return ""
}

// wireKind names the kind of w.
func wireKind(w *flagsv1.Value) string {
	switch w.GetKind().(type) {
	case *flagsv1.Value_Bool:
		return "bool"
	case *flagsv1.Value_Int:
		return "int"
	case *flagsv1.Value_Float:
		return "float"
	case *flagsv1.Value_String_:
		return "string"
	case *flagsv1.Value_Duration:
		return "duration"
	}
	return "nothing"
}

// encode is v, of a type kindOf knows, as it goes on the wire.
func encode(v reflect.Value) *flagsv1.Value {
	switch kindOf(v.Type()) {
	case "duration":
		return &flagsv1.Value{Kind: &flagsv1.Value_Duration{Duration: durationpb.New(time.Duration(v.Int()))}}
	case "bool":
		return &flagsv1.Value{Kind: &flagsv1.Value_Bool{Bool: v.Bool()}}
	case "string":
		return &flagsv1.Value{Kind: &flagsv1.Value_String_{String_: v.String()}}
	case "int":
		if v.CanUint() {
			return &flagsv1.Value{Kind: &flagsv1.Value_Int{Int: int64(v.Uint())}}
		}
		return &flagsv1.Value{Kind: &flagsv1.Value_Int{Int: v.Int()}}
	default:
		return &flagsv1.Value{Kind: &flagsv1.Value_Float{Float: v.Float()}}
	}
}

// decode is w as a value of type t, if it is one.
func decode(w *flagsv1.Value, t reflect.Type) (reflect.Value, error) {
	v := reflect.New(t).Elem()
	if want, got := kindOf(t), wireKind(w); want != got {
		return v, fmt.Errorf("takes a %s, not a %s", want, got)
	}
	switch k := w.GetKind().(type) {
	case *flagsv1.Value_Duration:
		if err := k.Duration.CheckValid(); err != nil {
			return v, err
		}
		d := k.Duration.AsDuration()
		// AsDuration saturates on overflow, but both endpoints are valid.
		if back := durationpb.New(d); back.Seconds != k.Duration.Seconds || back.Nanos != k.Duration.Nanos {
			return v, fmt.Errorf("%v is not a duration Go can hold", k.Duration)
		}
		v.SetInt(int64(d))
	case *flagsv1.Value_Bool:
		v.SetBool(k.Bool)
	case *flagsv1.Value_String_:
		v.SetString(k.String_)
	case *flagsv1.Value_Int:
		switch {
		case v.CanUint() && (k.Int < 0 || v.OverflowUint(uint64(k.Int))), v.CanInt() && v.OverflowInt(k.Int):
			return v, fmt.Errorf("%d does not fit a %s", k.Int, t.Kind())
		case v.CanUint():
			v.SetUint(uint64(k.Int))
		default:
			v.SetInt(k.Int)
		}
	case *flagsv1.Value_Float:
		if math.IsNaN(k.Float) || math.IsInf(k.Float, 0) || v.OverflowFloat(k.Float) {
			return v, fmt.Errorf("%v does not fit a %s", k.Float, t.Kind())
		}
		v.SetFloat(k.Float)
	}
	return v, nil
}

// travels reports why v cannot go on the wire as it is, if it cannot.
func travels(v reflect.Value) error {
	if v.Kind() == reflect.String && !utf8.ValidString(v.String()) {
		return fmt.Errorf("%q is not valid UTF-8", v.String())
	}
	if v.CanUint() && v.Uint() > math.MaxInt64 {
		return fmt.Errorf("%d is over %d, the most a flag holds", v.Uint(), int64(math.MaxInt64))
	}
	_, err := decode(encode(v), v.Type())
	return err
}

// less reports whether a is below b, two values of one number type.
func less(a, b reflect.Value) bool {
	switch {
	case a.CanInt():
		return a.Int() < b.Int()
	case a.CanUint():
		return a.Uint() < b.Uint()
	default:
		return a.Float() < b.Float()
	}
}

// text is v as people read it.
func text(v reflect.Value) string { return fmt.Sprint(v.Interface()) }
