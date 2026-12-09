package main

import (
	"os"
	"testing"
)

func TestSplitMode(t *testing.T) {
	ok := []struct {
		args         []string
		mode, target string
		rest         int
	}{
		{[]string{"--collect", "ssh", "--host", "h1"}, "collect", "ssh", 2},
		{[]string{"--collect=ssh", "--host", "h1"}, "collect", "ssh", 2},
		{[]string{"-collect", "ssh"}, "collect", "ssh", 0},
		{[]string{"--reads", "ssh", "--targets", "t"}, "reads", "ssh", 2},
		{[]string{"--plan", "k8s", "-n", "shop"}, "plan", "k8s", 2},
		{[]string{"--migrate=k8s"}, "migrate", "k8s", 0},
		{[]string{"--print-wrapper"}, "print-wrapper", "", 0},
		{[]string{"--version"}, "version", "", 0},
	}
	for _, c := range ok {
		mode, target, rest, err := splitMode(c.args)
		if err != nil || mode != c.mode || target != c.target || len(rest) != c.rest {
			t.Errorf("splitMode(%v) = %q, %q, %v, %v", c.args, mode, target, rest, err)
		}
	}
	bad := [][]string{
		nil,
		{"aws"},
		{"--collect"},
		{"--collect", "aws"},
		{"--collect", "--host", "h1"},
		{"--host", "h1", "--collect", "ssh"},
		{"--plan", "ssh"},
		{"--upload", "-f", "x.json"},
		{"--version=x"},
	}
	for _, args := range bad {
		if _, _, _, err := splitMode(args); err == nil {
			t.Errorf("splitMode(%v) should fail", args)
		}
	}
}

func TestWrapperEmbeddedIsTheReviewedFile(t *testing.T) {
	b, err := os.ReadFile("komolos-discover.sh")
	if err != nil || string(b) != string(wrapper) {
		t.Fatal("embedded wrapper differs from komolos-discover.sh")
	}
}
