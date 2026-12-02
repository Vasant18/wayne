package tool

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type address struct {
	City string `json:"city"`
	Zip  string `json:"zip,omitempty"`
}

type searchInput struct {
	Query   string            `json:"query" desc:"What to look for"`
	Limit   int               `json:"limit,omitempty"`
	Mode    string            `json:"mode" enum:"exact,fuzzy"`
	Score   *float64          `json:"score"`
	Tags    []string          `json:"tags,omitempty"`
	Where   address           `json:"where"`
	Labels  map[string]string `json:"labels,omitempty"`
	ignored string
	Skipped string `json:"-"`
}

func TestSchemaFor(t *testing.T) {
	s, err := SchemaFor(reflect.TypeFor[searchInput]())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(s)
	want := `{"type":"object","properties":{` +
		`"labels":{"type":"object","additionalProperties":{"type":"string"}},` +
		`"limit":{"type":"integer"},` +
		`"mode":{"type":"string","enum":["exact","fuzzy"]},` +
		`"query":{"type":"string","description":"What to look for"},` +
		`"score":{"type":"number"},` +
		`"tags":{"type":"array","items":{"type":"string"}},` +
		`"where":{"type":"object","properties":{"city":{"type":"string"},"zip":{"type":"string"}},"required":["city"],"additionalProperties":false}},` +
		`"required":["query","mode","where"],"additionalProperties":false}`
	if string(got) != want {
		t.Errorf("schema\n got %s\nwant %s", got, want)
	}
}

func TestSchemaForRejects(t *testing.T) {
	type node struct {
		Next *node `json:"next"`
	}
	type withChan struct {
		C chan int `json:"c"`
	}
	type badEnum struct {
		N int `json:"n" enum:"1,2"`
	}
	for name, typ := range map[string]reflect.Type{
		"recursive": reflect.TypeFor[node](),
		"chan":      reflect.TypeFor[withChan](),
		"int enum":  reflect.TypeFor[badEnum](),
		"int keys":  reflect.TypeFor[map[int]string](),
	} {
		if _, err := SchemaFor(typ); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestRunValidatesInput(t *testing.T) {
	var got searchInput
	search := New("search", "find things", func(_ context.Context, in searchInput) (string, error) {
		got = in
		return "ok", nil
	})

	cases := []struct {
		input   string
		wantErr string
	}{
		{`{"query":"go","mode":"exact","where":{"city":"BLR"}}`, ""},
		{`{"query":"go","mode":"exact","where":{"city":"BLR"},"score":null,"limit":null}`, ""},
		{`{"mode":"exact","where":{"city":"BLR"}}`, `input: missing required field "query"`},
		{`{"query":"go","mode":"regex","where":{"city":"BLR"}}`, `input.mode: "regex" is not one of exact, fuzzy`},
		{`{"query":"go","mode":"exact","where":{}}`, `input.where: missing required field "city"`},
		{`{"query":"go","mode":"exact","where":{"city":"BLR"},"limit":2.5}`, `input.limit: want an integer, got 2.5`},
		{`{"query":"go","mode":"exact","where":{"city":"BLR"},"tags":["a",1]}`, `input.tags[1]: want a string, got a number`},
		{`{"query":"go","mode":"exact","where":{"city":"BLR"},"extra":1}`, `unknown field "extra"`},
		{`[1,2]`, `input: want an object, got an array`},
		{`{"query":`, `not valid JSON`},
	}
	for _, c := range cases {
		_, err := search.Run(context.Background(), json.RawMessage(c.input))
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", c.input, err)
			}
			continue
		}
		var ie *InputError
		if !errors.As(err, &ie) || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: got %v, want InputError containing %q", c.input, err, c.wantErr)
		}
	}
	if got.Query != "go" || got.Where.City != "BLR" {
		t.Errorf("fn did not get the decoded input: %+v", got)
	}
}

func TestEmptyInputMeansEmptyObject(t *testing.T) {
	type none struct{}
	ping := New("ping", "", func(context.Context, none) (string, error) { return "pong", nil })
	if out, err := ping.Run(context.Background(), nil); err != nil || out != "pong" {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestRegistry(t *testing.T) {
	type none struct{}
	fn := func(context.Context, none) (string, error) { return "", nil }
	a, b := New("a", "", fn), New("b", "", fn, ReadOnly())

	r, err := NewRegistry(b, a)
	if err != nil {
		t.Fatal(err)
	}
	if specs := r.Specs(); specs[0].Name != "b" || specs[1].Name != "a" {
		t.Errorf("specs not in registration order: %v", specs)
	}
	if err := r.Register(New("a", "", fn)); err == nil {
		t.Error("duplicate name accepted")
	}
	if tl, ok := r.Get("b"); !ok || !tl.Info().ReadOnly {
		t.Error("Get(b) lost the tool or its options")
	}
}

func TestNewPanicsOnBadName(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("want a panic")
		}
	}()
	type none struct{}
	New("has space", "", func(context.Context, none) (string, error) { return "", nil })
}
