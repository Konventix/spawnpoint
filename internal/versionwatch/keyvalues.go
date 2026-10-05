/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package versionwatch implements the version watcher (spec §6.4): it reads the output of
// steamcmd "+app_info_print <appid>", extracts the build ID of a branch and makes sure a GameBuild
// for it exists.
package versionwatch

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Node is one entry of a Valve KeyValues (VDF text) document: either a string value or a block of
// child entries. Keys are compared case-insensitively, as Steam does.
type Node struct {
	Key      string
	Value    string
	Children []*Node
	IsBlock  bool
}

// Child returns the first child with the given key, or nil.
func (n *Node) Child(key string) *Node {
	if n == nil {
		return nil
	}
	for _, c := range n.Children {
		if strings.EqualFold(c.Key, key) {
			return c
		}
	}
	return nil
}

// Path follows keys from n and returns the node at the end, or nil if any step is missing.
func (n *Node) Path(keys ...string) *Node {
	for _, k := range keys {
		n = n.Child(k)
	}
	return n
}

type tokenKind int

const (
	tokString tokenKind = iota
	tokOpen
	tokClose
)

// token is one lexical element of KeyValues text. tokenize supports quoted and unquoted strings,
// the escapes \" \\ \n \t, "//" comments and skips conditionals like [$WIN32].
type token struct {
	kind tokenKind
	text string
	line int
}

func tokenize(text string) []token {
	var toks []token
	line := 1
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '/' && i+1 < len(text) && text[i+1] == '/':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case c == '{':
			toks = append(toks, token{tokOpen, "{", line})
			i++
		case c == '}':
			toks = append(toks, token{tokClose, "}", line})
			i++
		case c == '[':
			// Conditional like [$WIN32]; not relevant for app info, skip it.
			for i < len(text) && text[i] != ']' && text[i] != '\n' {
				i++
			}
			i++
		case c == '"':
			var b strings.Builder
			i++
			start := line
			for i < len(text) && text[i] != '"' {
				if text[i] == '\\' && i+1 < len(text) {
					switch text[i+1] {
					case 'n':
						b.WriteByte('\n')
					case 't':
						b.WriteByte('\t')
					case '\\', '"':
						b.WriteByte(text[i+1])
					default:
						b.WriteByte('\\')
						b.WriteByte(text[i+1])
					}
					i += 2
					continue
				}
				if text[i] == '\n' {
					line++
				}
				b.WriteByte(text[i])
				i++
			}
			i++ // closing quote
			toks = append(toks, token{tokString, b.String(), start})
		default:
			start := i
			for i < len(text) && !strings.ContainsRune(" \t\r\n{}\"", rune(text[i])) {
				i++
			}
			toks = append(toks, token{tokString, text[start:i], line})
		}
	}
	return toks
}

type kvParser struct {
	tokens []token
	pos    int
}

// parseBlock parses the entries of a block whose '{' was already consumed, up to and including
// the matching '}'.
func (p *kvParser) parseBlock(parent *Node) error {
	for p.pos < len(p.tokens) {
		t := p.tokens[p.pos]
		switch t.kind {
		case tokClose:
			p.pos++
			return nil
		case tokOpen:
			return fmt.Errorf("line %d: unexpected '{' without a key", t.line)
		}
		key := t.text
		p.pos++
		if p.pos >= len(p.tokens) {
			return fmt.Errorf("line %d: key %q has no value", t.line, key)
		}
		v := p.tokens[p.pos]
		switch v.kind {
		case tokOpen:
			p.pos++
			child := &Node{Key: key, IsBlock: true}
			if err := p.parseBlock(child); err != nil {
				return err
			}
			parent.Children = append(parent.Children, child)
		case tokString:
			p.pos++
			parent.Children = append(parent.Children, &Node{Key: key, Value: v.text})
		default:
			return fmt.Errorf("line %d: key %q has no value", t.line, key)
		}
	}
	return fmt.Errorf("unexpected end of input: missing '}'")
}

var digits = regexp.MustCompile(`^[0-9]{1,20}$`)

// AppInfo is the KeyValues block steamcmd prints for one app.
type AppInfo struct {
	root *Node
}

// ParseAppInfo extracts the block of appID from the output of
// "steamcmd +login anonymous +app_info_update 1 +app_info_print <appID> +quit". The output also
// contains steamcmd's progress lines; parsing starts at the line holding only "<appID>".
func ParseAppInfo(output string, appID int32) (*AppInfo, error) {
	id := strconv.Itoa(int(appID))
	start := regexp.MustCompile(`(?m)^[ \t]*"` + id + `"[ \t]*\r?$`).FindStringIndex(output)
	if start == nil {
		return nil, fmt.Errorf("no app info block for app %s in steamcmd output", id)
	}
	// Parse only this one entry: steamcmd may print more progress lines after it.
	p := &kvParser{tokens: tokenize(output[start[0]:])}
	if len(p.tokens) < 2 || p.tokens[1].kind != tokOpen {
		return nil, fmt.Errorf("app info for app %s is not a block", id)
	}
	p.pos = 2
	app := &Node{Key: id, IsBlock: true}
	if err := p.parseBlock(app); err != nil {
		return nil, fmt.Errorf("parse app info for app %s: %w", id, err)
	}
	return &AppInfo{root: app}, nil
}

// BranchBuildID returns the build ID of a branch ("public" is the default branch).
func (a *AppInfo) BranchBuildID(branch string) (string, error) {
	b := a.root.Path("depots", "branches", branch)
	if b == nil {
		return "", fmt.Errorf("branch %q not found in app info", branch)
	}
	id := b.Child("buildid")
	if id == nil || id.IsBlock {
		return "", fmt.Errorf("branch %q has no buildid", branch)
	}
	if !digits.MatchString(id.Value) {
		return "", fmt.Errorf("branch %q has invalid buildid %q", branch, id.Value)
	}
	return id.Value, nil
}
