package database

import (
	"reflect"
	"sync"
)

// cdrColumnFields are the CDR fields stored in their own columns. Every other
// *string field with a db tag (the vendor-specific identifiers) is stored in
// the cdr.vendor_metadata JSONB column under its db tag, so adding a vendor
// field to CDR needs no schema change.
var cdrColumnFields = map[string]bool{
	"id": true, "session_id": true, "node_id": true, "call_id": true,
	"caller_id": true, "callee_id": true, "recording_path": true,
	"transcription_id": true, "transport": true, "source_ip": true, "codec": true,
	"status": true, "error_message": true, "billing_code": true, "cost_center": true,
	"vendor_type": true, "ucid": true, "oracle_ucid": true, "conversation_id": true,
	"cisco_session_id": true,
}

var (
	vendorFieldsOnce sync.Once
	vendorFields     map[string]int // db tag -> field index in CDR
)

func cdrVendorFields() map[string]int {
	vendorFieldsOnce.Do(func() {
		vendorFields = map[string]int{}
		t := reflect.TypeOf(CDR{})
		strPtr := reflect.TypeOf((*string)(nil))
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := f.Tag.Get("db")
			if tag == "" || cdrColumnFields[tag] || f.Type != strPtr {
				continue
			}
			vendorFields[tag] = i
		}
	})
	return vendorFields
}

// vendorMetadata collects the non-empty vendor identifiers of the CDR.
func (c *CDR) vendorMetadata() map[string]string {
	out := map[string]string{}
	v := reflect.ValueOf(c).Elem()
	for tag, idx := range cdrVendorFields() {
		if p := v.Field(idx); !p.IsNil() && p.Elem().String() != "" {
			out[tag] = p.Elem().String()
		}
	}
	return out
}

// setVendorMetadata fills the vendor identifier fields from a decoded
// vendor_metadata object. Unknown keys are ignored.
func (c *CDR) setVendorMetadata(m map[string]string) {
	v := reflect.ValueOf(c).Elem()
	fields := cdrVendorFields()
	for tag, val := range m {
		idx, ok := fields[tag]
		if !ok {
			continue
		}
		s := val
		v.Field(idx).Set(reflect.ValueOf(&s))
	}
}
