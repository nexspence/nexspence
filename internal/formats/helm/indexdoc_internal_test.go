package helm

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// writeTo produces the document encoding/json would, byte for byte.
func TestEncodedIndex_WritesWhatEncodingJSONWrites(t *testing.T) {
	src := `
apiVersion: v1
annotations:
  owner: "<team & co>"
entries:
  zeta:
  - name: zeta
    version: 1.0.0
    urls: [zeta-1.0.0.tgz]
  alpha:
  - name: alpha
    version: 2.0.0
    created: 2024-01-02T03:04:05Z
    dependencies:
    - name: common
      version: ~2
  - name: alpha
    version: 1.0.0
  odd: not-a-list
generated: "2024-01-01T00:00:00Z"
serverInfo:
  contextPath: /charts
`
	for _, tc := range []struct {
		name string
		doc  func() map[string]any
	}{
		{"yaml", func() map[string]any {
			var doc map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(src), &doc))
			return doc
		}},
		{"no entries", func() map[string]any { return map[string]any{"apiVersion": "v1"} }},
		{"only entries", func() map[string]any {
			return map[string]any{"entries": map[string]any{"a": []any{map[string]any{"version": "1"}}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx, err := newEncodedIndex(tc.doc())
			require.NoError(t, err)
			var got bytes.Buffer
			n, err := idx.writeTo(&got)
			require.NoError(t, err)
			assert.Equal(t, int64(got.Len()), n)
			assert.Equal(t, n, idx.size())

			var want bytes.Buffer
			enc := json.NewEncoder(&want)
			enc.SetEscapeHTML(false)
			require.NoError(t, enc.Encode(tc.doc()))
			assert.Equal(t, want.String(), got.String())
		})
	}
}

// A YAML mapping with non-string keys is written with string keys.
func TestEncodedIndex_NonStringKeys(t *testing.T) {
	var doc map[string]any
	require.NoError(t, yaml.Unmarshal([]byte("entries:\n  a:\n  - version: \"1\"\n    annotations:\n      1: one\n"), &doc))
	idx, err := newEncodedIndex(doc)
	require.NoError(t, err)
	var buf bytes.Buffer
	_, err = idx.writeTo(&buf)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), `"annotations":{"1":"one"}`)
	assert.True(t, json.Valid(buf.Bytes()))
}

// Every chart version is named for the merge by its own name field, falling
// back to the key it is listed under.
func TestEncodedIndex_ChartNames(t *testing.T) {
	idx, err := newEncodedIndex(map[string]any{"entries": map[string]any{
		"listed": []any{
			map[string]any{"name": "real", "version": "1.0.0"},
			map[string]any{"version": "2.0.0"},
			"junk",
		},
	}})
	require.NoError(t, err)
	require.Len(t, idx.entries, 1)
	charts := idx.entries[0].charts
	require.Len(t, charts, 3)
	assert.Equal(t, encodedChart{name: "real", version: "1.0.0", raw: charts[0].raw, isChart: true}, charts[0])
	assert.Equal(t, "listed", charts[1].name)
	assert.False(t, charts[2].isChart)
}

// The second list contributes only the versions the first does not have.
func TestWriteChartIndex_FirstWins(t *testing.T) {
	var first, second chartList
	first.add(encodedChart{name: "w", version: "1", raw: []byte(`{"v":"first-1"}`), isChart: true})
	first.add(encodedChart{name: "w", version: "1", raw: []byte(`{"v":"dup"}`), isChart: true})
	second.add(encodedChart{name: "w", version: "1", raw: []byte(`{"v":"second-1"}`), isChart: true})
	second.add(encodedChart{name: "w", version: "2", raw: []byte(`{"v":"second-2"}`), isChart: true})
	second.add(encodedChart{name: "a", version: "1", raw: []byte(`{"v":"a"}`), isChart: true})

	var buf bytes.Buffer
	n, err := writeChartIndex(&buf, &first, &second, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC))
	require.NoError(t, err)
	assert.Equal(t, int64(buf.Len()), n)
	assert.Equal(t,
		`{"apiVersion":"v1","entries":{"a":[{"v":"a"}],"w":[{"v":"first-1"},{"v":"second-2"}]},"generated":"2024-01-02T03:04:05Z"}`+"\n",
		buf.String())
}

// The index is JSON a YAML reader accepts, with HTML characters unescaped.
func TestEncodedIndex_JSONThatYAMLReadersAccept(t *testing.T) {
	idx, err := newEncodedIndex(map[string]any{
		"apiVersion": "v1",
		"entries": map[string]any{
			"widget": []any{map[string]any{
				"name": "widget", "version": "1.2.3",
				"description": "a <b>chart</b> & more",
				"urls":        []any{"widget-1.2.3.tgz"},
			}},
		},
	})
	require.NoError(t, err)
	var buf bytes.Buffer
	_, err = idx.writeTo(&buf)
	require.NoError(t, err)
	require.True(t, json.Valid(buf.Bytes()), "the index is served as JSON")
	assert.Contains(t, buf.String(), "a <b>chart</b> & more", "HTML characters are not escaped")

	var viaYAML map[string]any
	require.NoError(t, yaml.Unmarshal(buf.Bytes(), &viaYAML), "a YAML reader accepts the JSON index")
	assert.Equal(t, "v1", viaYAML["apiVersion"])
}

func TestDecodeIndex_JSONAndYAML(t *testing.T) {
	fromJSON, err := decodeIndex([]byte(`{"apiVersion":"v1","entries":{"x":[{"name":"x","version":"1.0.0"}]}}`))
	require.NoError(t, err)
	fromYAML, err := decodeIndex([]byte("apiVersion: v1\nentries:\n  x:\n    - name: x\n      version: 1.0.0\n"))
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)

	_, err = decodeIndex([]byte("entries: [unclosed"))
	assert.Error(t, err)
}
