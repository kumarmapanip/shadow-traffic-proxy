package extract

import (
	"errors"
	"testing"
)

func TestJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{
			name:  "clean object",
			input: `{"a": 1, "b": [2, 3]}`,
			want:  `{"a":1,"b":[2,3]}`,
		},
		{
			name:  "clean array with whitespace",
			input: "\n  [1, 2, 3] \n",
			want:  `[1,2,3]`,
		},
		{
			name:  "fenced with json tag",
			input: "```json\n{\"a\": 1}\n```",
			want:  `{"a":1}`,
		},
		{
			name:  "fenced without language tag",
			input: "```\n[1, 2]\n```",
			want:  `[1,2]`,
		},
		{
			name:  "prose around object",
			input: `Sure! Here is the result: {"a": 1} Hope that helps.`,
			want:  `{"a":1}`,
		},
		{
			name:  "prose around fenced block",
			input: "Here you go:\n```json\n{\"a\": 2}\n```\nLet me know if you need more.",
			want:  `{"a":2}`,
		},
		{
			name:  "braces inside strings",
			input: `Result: {"text": "use } and { carefully", "n": 1} done`,
			want:  `{"text":"use } and { carefully","n":1}`,
		},
		{
			name:  "escaped quote inside string",
			input: `{"q": "she said \"hi\" {now}", "ok": true}`,
			want:  `{"q":"she said \"hi\" {now}","ok":true}`,
		},
		{
			name:  "nested objects in prose",
			input: `output: {"outer": {"inner": [1, {"deep": true}]}}.`,
			want:  `{"outer":{"inner":[1,{"deep":true}]}}`,
		},
		{
			name:  "fence containing invalid json falls back to balanced slice",
			input: "```json\nnot json {\"a\": 1}\n```",
			want:  `{"a":1}`,
		},
		{name: "empty input", input: "", wantErr: true},
		{name: "whitespace only", input: "  \n ", wantErr: true},
		{name: "no json at all", input: "no json here", wantErr: true},
		{name: "unbalanced brackets", input: "just [brackets", wantErr: true},
		{
			name:    "unterminated string swallows brace",
			input:   `{"a": "}`,
			wantErr: true,
		},
		{
			name:    "mismatched brackets",
			input:   `{"a": [1, 2}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := JSON(tt.input)
			if tt.wantErr {
				if !errors.Is(err, ErrNoJSON) {
					t.Fatalf("expected ErrNoJSON, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}
