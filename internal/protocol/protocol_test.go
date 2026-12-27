package protocol

import (
	"reflect"
	"testing"
)

func TestDecodeToolResultsValidation(t *testing.T) {
	malformed := []string{
		`{"type":"tool.results"}`,
		`{"type":"tool.results","data":null}`,
		`{"type":"tool.results","data":{}}`,
		`{"type":"tool.results","data":{"results":null}}`,
		`{"type":"tool.results","data":{"results":{}}}`,
		`{"type":"tool.results","data":{"results":[null]}}`,
		`{"type":"tool.results","data":{"results":[{"content":"x"}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":null,"content":"x"}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":3,"content":"x"}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1"}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":null}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":3}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":false}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":{}}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":[]}]}}`,
	}
	for _, frame := range malformed {
		message, err := DecodeClient([]byte(frame))
		if err != nil {
			t.Fatalf("%s: decode error %v", frame, err)
		}
		results, ok := message.(ToolResults)
		if !ok || !results.Malformed {
			t.Fatalf("%s: got %#v, want malformed ToolResults", frame, message)
		}
	}

	valid := []string{
		`{"type":"tool.results","data":{"results":[]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":""}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":"12:34"},{"id":"call_2","content":""}]}}`,
	}
	want := [][]ToolResult{
		{},
		{{ID: "call_1", Content: ""}},
		{{ID: "call_1", Content: "12:34"}, {ID: "call_2", Content: ""}},
	}
	for index, frame := range valid {
		message, err := DecodeClient([]byte(frame))
		if err != nil {
			t.Fatalf("%s: decode error %v", frame, err)
		}
		results, ok := message.(ToolResults)
		if !ok || results.Malformed || !reflect.DeepEqual(results.Results, want[index]) {
			t.Fatalf("%s: got %#v, want %+v", frame, message, want[index])
		}
	}
}
