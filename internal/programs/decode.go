package programs

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"

	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// maxDepth is how deep a request may be nested; its own structure takes ten of it.
const maxDepth = 64

var errMalformed = errors.New("malformed")

func request(kind signal) proto.Message {
	if kind == logs {
		return &collog.ExportLogsServiceRequest{}
	}
	return &coltrace.ExportTraceServiceRequest{}
}

// count answers how many records and messages a request holds, without building it: a megabyte of empty
// spans takes 150 megabytes as objects.
func count(raw []byte, kind signal, isJSON bool) (records, parts int, err error) {
	c := counter{record: (&tracepb.Span{}).ProtoReflect().Descriptor(), lists: map[string]bool{"spans": true}}
	if kind == logs {
		c = counter{record: (&logpb.LogRecord{}).ProtoReflect().Descriptor(), lists: map[string]bool{"logRecords": true, "log_records": true}}
	}
	if isJSON {
		if len(bytes.TrimSpace(raw)) == 0 {
			return 0, 0, nil
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		err = c.json(d, "", false, 0)
	} else {
		err = c.wire(request(kind).ProtoReflect().Descriptor(), raw, 0)
	}
	return c.records, c.parts, err
}

type counter struct {
	record         protoreflect.MessageDescriptor
	lists          map[string]bool // the JSON names of the lists of records
	records, parts int
}

func (c *counter) wire(message protoreflect.MessageDescriptor, b []byte, depth int) error {
	if depth > maxDepth {
		return errMalformed
	}
	fields := message.Fields()
	for len(b) > 0 {
		number, kind, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errMalformed
		}
		b = b[n:]
		if field := fields.ByNumber(number); field != nil && field.Message() != nil && kind == protowire.BytesType {
			inner, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return errMalformed
			}
			b = b[n:]
			c.parts++
			if field.Message().FullName() == c.record.FullName() {
				c.records++
			}
			if len(inner) > 0 {
				if err := c.wire(field.Message(), inner, depth+1); err != nil {
					return err
				}
			}
			continue
		}
		if n = protowire.ConsumeFieldValue(number, kind, b); n < 0 {
			return errMalformed
		}
		b = b[n:]
	}
	return nil
}

// json walks one value. name is the key it, or the list around it, stands under.
func (c *counter) json(d *json.Decoder, name string, listed bool, depth int) error {
	token, err := d.Token()
	if err != nil || depth > 2*maxDepth {
		return errMalformed
	}
	open, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	c.parts++
	if open == '{' && listed && c.lists[name] {
		c.records++
	}
	for d.More() {
		if open == '{' {
			key, err := d.Token()
			if err != nil {
				return errMalformed
			}
			name, _ = key.(string)
		}
		if err := c.json(d, name, open == '[', depth+1); err != nil {
			return err
		}
	}
	if _, err := d.Token(); err != nil {
		return errMalformed
	}
	return nil
}

// group is the records of one scope.
type group struct {
	resource *resource.Resource
	scope    *common.InstrumentationScope
	spans    []*tracepb.Span
	logs     []*logpb.LogRecord
}

func decode(raw []byte, kind signal, isJSON bool) ([]group, error) {
	message := request(kind)
	var err error
	if isJSON {
		err = protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 2 * maxDepth}.Unmarshal(raw, message)
	} else {
		err = proto.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 2 * maxDepth}.Unmarshal(raw, message)
	}
	if err != nil {
		return nil, errMalformed // the error quotes the body
	}
	var out []group
	switch m := message.(type) {
	case *coltrace.ExportTraceServiceRequest:
		for _, of := range m.GetResourceSpans() {
			for _, scope := range of.GetScopeSpans() {
				out = append(out, group{resource: of.GetResource(), scope: scope.GetScope(), spans: scope.GetSpans()})
			}
		}
	case *collog.ExportLogsServiceRequest:
		for _, of := range m.GetResourceLogs() {
			for _, scope := range of.GetScopeLogs() {
				out = append(out, group{resource: of.GetResource(), scope: scope.GetScope(), logs: scope.GetLogRecords()})
			}
		}
	}
	return out, nil
}

// identifier is a trace's or span's id of size bytes, or none. OTLP's JSON has it in hex, which protojson
// read as base64: writing it back gives the hex again.
func identifier(id []byte, size int, isJSON bool) []byte {
	if isJSON && len(id) == size*3/2 {
		id, _ = hex.DecodeString(base64.StdEncoding.EncodeToString(id))
	}
	if len(id) != size {
		return nil
	}
	return id
}
