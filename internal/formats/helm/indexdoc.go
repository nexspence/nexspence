package helm

// index.yaml is served as JSON. JSON is YAML, so every YAML reader still
// accepts it, and Helm itself checks for JSON first (jsonOrYamlUnmarshal in
// pkg/repo/index.go, Helm 3 and 4) — `helm repo index --json` writes the same
// form. The reason is memory: gopkg.in/yaml.v3 needs gigabytes to serialize an
// index of tens of megabytes (on a 33 MB merged index yaml.Marshal allocates
// ~2.6 GB and peaks at ~1.5 GB of live heap, against ~130 MB and ~80 MB for
// encoding/json).
//
// An index is kept with every chart version already serialized. Writing one
// out — a proxy's catalog whole, or a group's merged from its members — is then
// copying bytes: nothing is decoded or encoded per request, and a group merges
// its members by reference instead of holding a second copy of every catalog.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"gopkg.in/yaml.v3"
)

// decodeIndex parses an index document that is either JSON — what this
// server and `helm repo index --json` produce — or YAML.
func decodeIndex(data []byte) (map[string]any, error) {
	var doc map[string]any
	if json.Valid(data) {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			return nil, err
		}
		return doc, nil
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// encodedChart is one chart version of an index.
type encodedChart struct {
	name    string // the entry's "name", else the entries key it is listed under
	version string
	raw     []byte // the entry as JSON
	isChart bool   // the entry is a mapping; anything else is kept only for the member's own catalog
}

// encodedEntry is one key of an index's entries.
type encodedEntry struct {
	key    string
	charts []encodedChart
	raw    []byte // the value as JSON when it is not a list
}

// encodedIndex is an index document ready to be written: the top-level fields
// other than entries, and the entries, both in key order as encoding/json
// writes a map.
type encodedIndex struct {
	fields     []encodedField
	hasEntries bool
	entries    []encodedEntry
}

type encodedField struct {
	key  string
	pair []byte // "key":value
}

// newEncodedIndex serializes doc chart version by chart version.
func newEncodedIndex(doc map[string]any) (*encodedIndex, error) {
	idx := &encodedIndex{}
	for k, v := range doc {
		if k == "entries" {
			if entries, ok := v.(map[string]any); ok {
				idx.hasEntries = true
				if err := idx.encodeEntries(entries); err != nil {
					return nil, err
				}
				continue
			}
		}
		pair, err := encodePair(k, v)
		if err != nil {
			return nil, err
		}
		idx.fields = append(idx.fields, encodedField{key: k, pair: pair})
	}
	sort.Slice(idx.fields, func(i, j int) bool { return idx.fields[i].key < idx.fields[j].key })
	return idx, nil
}

func (idx *encodedIndex) encodeEntries(entries map[string]any) error {
	idx.entries = make([]encodedEntry, 0, len(entries))
	for key, v := range entries {
		entry := encodedEntry{key: key}
		list, isList := v.([]any)
		if !isList {
			raw, err := encodeJSON(v)
			if err != nil {
				return err
			}
			entry.raw = raw
			idx.entries = append(idx.entries, entry)
			continue
		}
		entry.charts = make([]encodedChart, 0, len(list))
		for _, item := range list {
			raw, err := encodeJSON(item)
			if err != nil {
				return err
			}
			chart := encodedChart{name: key, raw: raw}
			if m, ok := item.(map[string]any); ok {
				chart.isChart = true
				if n := asString(m["name"]); n != "" {
					chart.name = n
				}
				chart.version = asString(m["version"])
			}
			entry.charts = append(entry.charts, chart)
		}
		idx.entries = append(idx.entries, entry)
	}
	sort.Slice(idx.entries, func(i, j int) bool { return idx.entries[i].key < idx.entries[j].key })
	return nil
}

// writeTo writes the document as JSON.
func (idx *encodedIndex) writeTo(w io.Writer) (int64, error) {
	iw := newIndexWriter(w)
	iw.str("{")
	first := true
	entriesDone := !idx.hasEntries
	writeEntries := func() {
		if !first {
			iw.str(",")
		}
		first = false
		iw.str(`"entries":{`)
		for i, e := range idx.entries {
			if i > 0 {
				iw.str(",")
			}
			iw.key(e.key)
			if e.raw != nil {
				iw.bytes(e.raw)
				continue
			}
			iw.charts(e.charts)
		}
		iw.str("}")
		entriesDone = true
	}
	for _, f := range idx.fields {
		if !entriesDone && f.key > "entries" {
			writeEntries()
		}
		if !first {
			iw.str(",")
		}
		first = false
		iw.bytes(f.pair)
	}
	if !entriesDone {
		writeEntries()
	}
	iw.str("}\n")
	return iw.finish()
}

// size is the length writeTo writes.
func (idx *encodedIndex) size() int64 {
	n, _ := idx.writeTo(io.Discard)
	return n
}

// indexWriter writes JSON fragments, keeping the first error.
type indexWriter struct {
	w   *bufio.Writer
	n   int64
	err error
}

func newIndexWriter(w io.Writer) *indexWriter {
	return &indexWriter{w: bufio.NewWriterSize(w, 64<<10)}
}

func (iw *indexWriter) bytes(b []byte) {
	if iw.err != nil {
		return
	}
	n, err := iw.w.Write(b)
	iw.n += int64(n)
	iw.err = err
}

func (iw *indexWriter) str(s string) {
	if iw.err != nil {
		return
	}
	n, err := iw.w.WriteString(s)
	iw.n += int64(n)
	iw.err = err
}

// key writes a JSON object key and its colon.
func (iw *indexWriter) key(k string) {
	iw.value(k)
	iw.str(":")
}

// value writes a JSON value.
func (iw *indexWriter) value(v any) {
	raw, err := encodeJSON(v)
	if err != nil && iw.err == nil {
		iw.err = err
	}
	iw.bytes(raw)
}

// charts writes a JSON array of chart versions.
func (iw *indexWriter) charts(charts []encodedChart) {
	iw.str("[")
	for i, c := range charts {
		if i > 0 {
			iw.str(",")
		}
		iw.bytes(c.raw)
	}
	iw.str("]")
}

func (iw *indexWriter) finish() (int64, error) {
	if iw.err == nil {
		iw.err = iw.w.Flush()
	}
	return iw.n, iw.err
}

func encodePair(k string, v any) ([]byte, error) {
	key, err := encodeJSON(k)
	if err != nil {
		return nil, err
	}
	val, err := encodeJSON(v)
	if err != nil {
		return nil, err
	}
	return append(append(key, ':'), val...), nil
}

// encodeJSON is json.Marshal without HTML escaping and without the trailing
// newline. A YAML mapping with non-string keys is written with its keys as
// strings, as Helm itself reads YAML (sigs.k8s.io/yaml converts to JSON).
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(jsonSafe(v)); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// jsonSafe returns v with every map[any]any turned into a map[string]any.
func jsonSafe(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = jsonSafe(x)
		}
		return t
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[fmt.Sprint(k)] = jsonSafe(x)
		}
		return m
	case []any:
		for i, x := range t {
			t[i] = jsonSafe(x)
		}
		return t
	default:
		return v
	}
}
