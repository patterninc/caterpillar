package converter

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestUnmarshalFailOnError(t *testing.T) {

	tests := []struct {
		name   string
		config string
		want   bool
	}{
		{name: "set", config: "name: convert\nformat: xlsx\nfail_on_error: true\n", want: true},
		{name: "unset", config: "name: convert\nformat: xlsx\n", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &core{}
			if err := yaml.Unmarshal([]byte(tt.config), c); err != nil {
				t.Fatal(err)
			}
			if got := c.GetFailOnError(); got != tt.want {
				t.Errorf("GetFailOnError() = %v, want %v", got, tt.want)
			}
		})
	}

}

func TestUnmarshalIgnoresTaskConcurrency(t *testing.T) {

	c := &core{}
	if err := yaml.Unmarshal([]byte("name: convert\nformat: csv\ntask_concurrency: 5\n"), c); err != nil {
		t.Fatal(err)
	}

	if got := c.GetTaskConcurrency(); got != 1 {
		t.Errorf("GetTaskConcurrency() = %d, want 1", got)
	}

}
