package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

//go:embed known/failures.json
var failuresJSON []byte

// failure is an error that was met and worked out on a real cluster. The
// website publishes the same file, one page per slug.
type failure struct {
	Slug    string   `json:"slug"`
	Title   string   `json:"title"`
	Match   []string `json:"match"` // regular expressions, case-insensitive
	Message string   `json:"message"`
	Cause   string   `json:"cause"`
	Fix     string   `json:"fix"`
	Avoid   string   `json:"avoid"`
	Seen    string   `json:"seen"` // what the entry is based on, and what was not tested

	re []*regexp.Regexp
}

func (f failure) url() string { return "https://efekaya.io/crossplane-errors/" + f.Slug }

var knownFailures = sync.OnceValue(func() []failure {
	var out []failure
	if err := json.Unmarshal(failuresJSON, &out); err != nil {
		panic("known/failures.json: " + err.Error()) // a test reads it
	}
	for i := range out {
		for _, m := range out[i].Match {
			out[i].re = append(out[i].re, regexp.MustCompile("(?i)"+m))
		}
	}
	return out
})

// matchFailures returns the failures whose patterns occur in text, in file order.
func matchFailures(text string) (out []failure) {
	for _, f := range knownFailures() {
		for _, re := range f.re {
			if re.MatchString(text) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// knownFor matches what the provider reports about a resource.
func knownFor(u *unstructured.Unstructured) []failure {
	ready, _ := getCondition(u, "Ready")
	synced, _ := getCondition(u, "Synced")
	return matchFailures(synced.Message + "\n" + ready.Message)
}

func printFailure(w io.Writer, st style, f failure) {
	fmt.Fprintln(w, st.bold(f.Title))
	for _, l := range [][2]string{{"Message", f.Message}, {"Cause", f.Cause}, {"Fix", f.Fix}, {"Avoid it", f.Avoid}, {"Seen", f.Seen}, {"Page", f.url()}} {
		fmt.Fprintln(w, wrap(l[1], fmt.Sprintf("  %-9s ", l[0]), strings.Repeat(" ", 12), termWidth()))
	}
}

func cmdKnown(args []string) int {
	fs := flag.NewFlagSet("known", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, err := parse(fs, args)
	if err != nil {
		return badUsage("known", err.Error())
	}
	text := strings.Join(pos, " ")
	if text == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fail(err)
		}
		text = string(b)
	}
	st := newStyle(os.Stdout)
	hits := matchFailures(text)
	for i, f := range hits {
		if i > 0 {
			fmt.Println()
		}
		printFailure(os.Stdout, st, f)
	}
	if len(hits) > 0 {
		return 0
	}
	if text != "" {
		fmt.Println("No known failure matches this text. These are known:")
	}
	for _, f := range knownFailures() {
		fmt.Printf("  %s\n    %s\n", f.Title, f.url())
	}
	if text != "" {
		return 1
	}
	return 0
}
