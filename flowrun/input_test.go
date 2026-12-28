package flowrun

import (
	"errors"
	"testing"
	"time"
)

type deployIn struct {
	Env     string            `json:"env"`
	Replica int               `json:"replicas"`
	Force   bool              `json:"force"`
	Wait    time.Duration     `json:"wait"`
	Labels  map[string]string `json:"labels"`
	Hidden  string            `json:"-"`
}

func TestParseInputFillsFieldsInOrder(t *testing.T) {
	in, err := parseInput[deployIn]([]string{"prod", "3"})
	if err != nil || in.Env != "prod" || in.Replica != 3 {
		t.Fatalf("%+v %v", in, err)
	}
}

func TestParseInputFlags(t *testing.T) {
	in, err := parseInput[deployIn]([]string{"--env=stage", "--force", "--wait=2m", `--labels={"a":"b"}`, "--Replicas=2"})
	if err != nil || in.Env != "stage" || !in.Force || in.Wait != 2*time.Minute || in.Labels["a"] != "b" || in.Replica != 2 {
		t.Fatalf("%+v %v", in, err)
	}
	in, err = parseInput[deployIn]([]string{`--input={"env":"x","replicas":1}`, "--replicas=4"})
	if err != nil || in.Env != "x" || in.Replica != 4 {
		t.Fatalf("flags after --input: %+v %v", in, err)
	}
}

func TestParseInputRefusesWhatItCannotPlace(t *testing.T) {
	for _, args := range [][]string{
		{"a", "1", "true", "1s", "extra"},
		{"--nope=1"},
		{"--hidden=1"},
		{"--replicas=many"},
		{"--labels=a"},
		{"--env"},
	} {
		if _, err := parseInput[deployIn](args); !errors.Is(err, ErrUsage) {
			t.Errorf("%v: err = %v", args, err)
		}
	}
}

func TestParseInputOfAString(t *testing.T) {
	s, err := parseInput[string]([]string{"prod"})
	if err != nil || s != "prod" {
		t.Fatalf("%q %v", s, err)
	}
	if _, err := parseInput[string]([]string{"a", "b"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("two words for a string: %v", err)
	}
	if _, err := parseInput[[]int]([]string{"1"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("a word for a slice: %v", err)
	}
	if v, err := parseInput[[]int]([]string{"--input=[1,2]"}); err != nil || len(v) != 2 {
		t.Fatalf("--input of a slice: %v %v", v, err)
	}
}
