package compare

import "testing"

func TestEqual(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{
			name: "key order ignored",
			a:    `{"a":1,"b":2}`,
			b:    `{"b":2,"a":1}`,
			want: true,
		},
		{
			name: "whitespace ignored",
			a:    "{ \"a\" : 1 }",
			b:    `{"a":1}`,
			want: true,
		},
		{
			name: "nested equality",
			a:    `{"x":{"y":[1,2,{"z":null}]}}`,
			b:    `{"x":{"y":[1,2,{"z":null}]}}`,
			want: true,
		},
		{
			name: "array order matters",
			a:    `[1,2]`,
			b:    `[2,1]`,
			want: false,
		},
		{
			name: "number formatting matters",
			a:    `{"n":1}`,
			b:    `{"n":1.0}`,
			want: false,
		},
		{
			name: "large integers keep precision",
			a:    `{"n":9007199254740993}`,
			b:    `{"n":9007199254740993}`,
			want: true,
		},
		{
			name: "different value",
			a:    `{"a":1}`,
			b:    `{"a":2}`,
			want: false,
		},
		{
			name: "string vs number",
			a:    `{"a":"1"}`,
			b:    `{"a":1}`,
			want: false,
		},
		{
			name: "invalid left side",
			a:    `{nope`,
			b:    `{"a":1}`,
			want: false,
		},
		{
			name: "invalid right side",
			a:    `{"a":1}`,
			b:    `not json`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Equal([]byte(tt.a), []byte(tt.b)); got != tt.want {
				t.Fatalf("Equal(%s, %s) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}
