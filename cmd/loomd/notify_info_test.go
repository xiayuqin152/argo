package main

import (
	"reflect"
	"testing"

	"loom/internal/server"
)

// Every field the notification reads is copied from the server's notice
// (FT104-03 added Async; nothing else covered the copy).
func TestNoticeInfoCopiesEveryField(t *testing.T) {
	var in server.AgentNoticeInfo
	src := reflect.ValueOf(&in).Elem()
	for i := 0; i < src.NumField(); i++ {
		switch f := src.Field(i); f.Kind() {
		case reflect.String:
			f.SetString(src.Type().Field(i).Name)
		case reflect.Bool:
			f.SetBool(true)
		default:
			t.Fatalf("unhandled field %s", src.Type().Field(i).Name)
		}
	}
	out := reflect.ValueOf(noticeInfo(in))
	for i := 0; i < out.NumField(); i++ {
		name := out.Type().Field(i).Name
		if want := src.FieldByName(name); !want.IsValid() || !reflect.DeepEqual(out.Field(i).Interface(), want.Interface()) {
			t.Errorf("%s: got %v", name, out.Field(i).Interface())
		}
	}
}
