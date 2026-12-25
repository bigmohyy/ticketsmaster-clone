package main

import (
	"io"
	"strings"
	"testing"
)

// run refuses bad arguments before it reads DATABASE_URL or connects, each
// with a message saying what is wrong.
func TestRunArgumentErrors(t *testing.T) {
	t.Setenv("DATABASE_URL", "") // a refused argument never gets as far as this
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"no command":                  {nil, "usage:"},
		"unknown command":             {[]string{"delete", "-owner", "a@b.example"}, `unknown command "delete"`},
		"unknown flag":                {[]string{"create", "-colour", "red"}, "flag provided but not defined"},
		"stray argument":              {[]string{"create", "-name", "X", "-owner", "a@b.example", "extra"}, `unexpected argument "extra"`},
		"create without name":         {[]string{"create", "-owner", "a@b.example"}, "-name is required"},
		"create, blank name":          {[]string{"create", "-name", "  ", "-owner", "a@b.example"}, "-name is required"},
		"create without owner":        {[]string{"create", "-name", "X"}, "-owner is required"},
		"add-owner without org":       {[]string{"add-owner", "-owner", "a@b.example"}, "-org is required"},
		"add-owner, org 0":            {[]string{"add-owner", "-org", "0", "-owner", "a@b.example"}, "-org is required"},
		"add-owner, negative org":     {[]string{"add-owner", "-org", "-4", "-owner", "a@b.example"}, "-org is required"},
		"add-owner, org not a number": {[]string{"add-owner", "-org", "one", "-owner", "a@b.example"}, "invalid value"},
		"add-owner without owner":     {[]string{"add-owner", "-org", "1"}, "-owner is required"},
		"valid, no database":          {[]string{"add-owner", "-org", "1", "-owner", "a@b.example"}, "DATABASE_URL is not set"},
		"create-team without name":    {[]string{"create-team", "-subcategory", "1", "-venue", "1"}, "-name is required"},
		"create-team without subcat":  {[]string{"create-team", "-name", "Giants", "-venue", "1"}, "-subcategory and -venue are required"},
		"create-team, venue 0":        {[]string{"create-team", "-name", "Giants", "-subcategory", "1", "-venue", "0"}, "-subcategory and -venue are required"},
		"create-team, no database":    {[]string{"create-team", "-name", "Giants", "-subcategory", "1", "-venue", "1"}, "DATABASE_URL is not set"},
		"create-team with -owner":     {[]string{"create-team", "-name", "Giants", "-subcategory", "1", "-venue", "1", "-owner", "a@b.example"}, "create-team doesn't use -owner"},
		"create with -venue, -org":    {[]string{"create", "-name", "X", "-owner", "a@b.example", "-venue", "1", "-org", "2"}, "create doesn't use -org, -venue"},
		"add-owner with -name":        {[]string{"add-owner", "-org", "1", "-owner", "a@b.example", "-name", "X"}, "add-owner doesn't use -name"},
		"create with -subcategory":    {[]string{"create", "-name", "X", "-owner", "a@b.example", "-subcategory", "0"}, "create doesn't use -subcategory"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(tt.args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("run(%q) = %v, want an error containing %q", tt.args, err, tt.want)
			}
		})
	}
}
