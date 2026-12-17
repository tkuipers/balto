// Package agent holds what a real agent is told, and the tools it gets, for each duty.
package agent

import (
	"embed"
	"fmt"
	"slices"
	"strings"

	m "balto/internal/machine"
	"balto/internal/mcp"
)

//go:embed prompts/*.md
var prompts embed.FS

// Duties are those that real agents can do so far.
var Duties = m.PlanDuties

// finishing lists the tools that end each duty's job.
var finishing = map[m.Duty][]string{
	m.Plan:         {"send_message", "say_ready"},
	m.CheckSpec:    {"submit_spec_check"},
	m.Analyse:      {"submit_changes"},
	m.CheckChanges: {"submit_change_check"},
}

// Finishes reports whether a successful call of this tool ends the job.
func Finishes(d m.Duty, tool string) bool { return slices.Contains(finishing[d], tool) }

// Prompt returns the instructions for a duty.
func Prompt(d m.Duty) (string, error) {
	own, err := prompts.ReadFile("prompts/" + string(d) + ".md")
	if err != nil {
		return "", fmt.Errorf("there are no instructions for %s", d)
	}
	common, err := prompts.ReadFile("prompts/common.md")
	return strings.ReplaceAll(string(common), "{{finish}}", strings.Join(finishing[d], " or ")) + "\n" + string(own), err
}

type object = map[string]any

func text(about string) object { return object{"type": "string", "description": about} }
func number(about string) object {
	return object{"type": "integer", "description": about}
}
func list(of object, about string) object {
	return object{"type": "array", "items": of, "description": about}
}

// shape describes an object. Fields that end in ? may be left out.
func shape(fields object) object {
	props, need := object{}, []string{}
	for name, f := range fields {
		short, optional := strings.CutSuffix(name, "?")
		props[short] = f
		if !optional {
			need = append(need, short)
		}
	}
	slices.Sort(need)
	return object{"type": "object", "properties": props, "required": need, "additionalProperties": false}
}

var fileTools = []mcp.Tool{
	{Name: "list_files", Description: "List the project's files, with their sizes.", Schema: shape(object{
		"path?":    text("only under this folder"),
		"pattern?": text("only names like this, for example *.go or internal/**/*_test.go"),
	})},
	{Name: "read_file", Description: "Read a file of the project. Lines are numbered.", Schema: shape(object{
		"path":   text("the file"),
		"from?":  number("the first line to read; 1 if left out"),
		"lines?": number("how many lines; 2000 if left out"),
	})},
	{Name: "search", Description: "Find the lines in the project's files that match a regular expression (Go syntax).", Schema: shape(object{
		"regex":    text("what to look for"),
		"path?":    text("only under this folder"),
		"pattern?": text("only in files with names like this, for example *.go"),
	})},
}

// IsFileTool reports whether a tool works on the job's files, and not through the server.
func IsFileTool(name string) bool {
	return slices.ContainsFunc(fileTools, func(t mcp.Tool) bool { return t.Name == name })
}

var requirement = shape(object{
	"text":    text("one thing that must be true, in words that somebody who was not there can test"),
	"judged?": object{"type": "boolean", "description": "true only if no test could ever check it, such as whether a text is easy to read"},
})

var balto = map[string]mcp.Tool{
	"get_piece": {Description: "Get your job: everything the server has for you. Call this first.", Schema: shape(object{})},
	"get_project": {Description: "List the requirements that this project has already met, or is being built to meet. " +
		"It knows only what Balto built, so an empty list does not mean that the project is empty.", Schema: shape(object{})},
	"update_spec": {Description: "Save a new version of the whole spec. It replaces the last version, so include everything that still holds.", Schema: shape(object{
		"base": number("the spec_version that you read; 0 if there is no spec yet"),
		"spec": shape(object{
			"title":         text("a short name for this work"),
			"requirements":  list(requirement, "in order; the server numbers them"),
			"out_of_scope?": text("what this deliberately leaves out"),
			"assumptions?":  list(text("something you took for granted and the user has not confirmed"), "open assumptions"),
		}),
	})},
	"send_message": {Description: "Answer the user. This ends your turn.", Schema: shape(object{"text": text("what to say, as plain text for a terminal")})},
	"say_ready": {Description: "Answer the user, and say that you think the spec is ready. This ends your turn, and an auditor then reads the spec cold.",
		Schema: shape(object{"text": text("what to say, as plain text for a terminal")})},
	"submit_spec_check": {Description: "Give your findings. An empty list means that you could build and test this without asking anything.", Schema: shape(object{
		"findings": list(shape(object{
			"requirement?": number("the requirement it is about, if it is about one"),
			"problem":      text("what is unclear, missing, contradictory or impossible to test, and what would settle it; at most 150 words"),
		}), "most important first"),
	})},
	"submit_changes": {Description: "Submit the list of what the new spec means for what exists. The server refuses a list that leaves out a requirement of the new spec, or a recorded feature.",
		Schema: shape(object{
			"items": list(shape(object{
				"action":       object{"type": "string", "enum": []string{"add", "change", "remove", "keep"}},
				"requirement?": number("the requirement of the new spec that asks for this"),
				"piece?":       number("for a recorded feature: its piece"),
				"existing?":    number("for a recorded feature: its requirement number in that piece"),
				"paths?":       list(text("a file or folder"), "the code it touches; needed to change or remove code that is not a recorded feature"),
				"why?":         text("the reason, in a sentence"),
			}), "one line for each thing"),
			"clashes?": list(shape(object{
				"piece": number("the recorded feature's piece"), "existing": number("its requirement number"), "why": text("how the new spec contradicts it without saying so"),
			}), "recorded features that the new spec contradicts without saying so"),
		})},
	"submit_change_check": {Description: "Accept the analyst's list, or send it back.", Schema: shape(object{
		"pass":    object{"type": "boolean"},
		"reason?": text("what is wrong with it, if you send it back; at most 150 words"),
	})},
}

var toolsFor = map[m.Duty][]string{
	m.Plan:         {"get_piece", "get_project", "update_spec", "send_message", "say_ready"},
	m.CheckSpec:    {"get_piece", "submit_spec_check"},
	m.Analyse:      {"get_piece", "get_project", "submit_changes"},
	m.CheckChanges: {"get_piece", "submit_change_check"},
}

// Tools returns the tools for a duty.
func Tools(d m.Duty) []mcp.Tool {
	var all []mcp.Tool
	for _, name := range toolsFor[d] {
		t := balto[name]
		t.Name = name
		all = append(all, t)
	}
	return append(all, fileTools...)
}
