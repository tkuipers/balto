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

// Duties are those that real agents can do: all of them.
var Duties = slices.Concat(m.PlanDuties, m.Duties)

// finishing lists the tools that end each duty's job.
var finishing = map[m.Duty][]string{
	m.Plan:         {"send_message", "say_ready"},
	m.CheckSpec:    {"submit_spec_check"},
	m.Analyse:      {"submit_changes"},
	m.CheckChanges: {"submit_change_check"},

	m.Design:           {"submit_plan", "submit_split"},
	m.PlanReview:       {"submit_plan_review"},
	m.Tests:            {"submit_tests"}, // with done
	m.CheckTests:       {"submit_test_check"},
	m.Build:            {"submit_result"},
	m.WrongAnswers:     {"submit_wrong_answers"},
	m.Ruling:           {"submit_ruling"},
	m.Audit:            {"submit_verdict"},
	m.Judge:            {"submit_verdict"},
	m.Describe:         {"submit_description", "report_mismatch"},
	m.CheckDescription: {"submit_verdict"},
	m.Setup:            {"submit_recipe"},
	m.Vet:              {"submit_concerns"},
}

// Finishes reports whether a successful call of this tool ends the job.
func Finishes(d m.Duty, tool string) bool { return slices.Contains(finishing[d], tool) }

// Prompt returns the instructions for a duty.
func Prompt(d m.Duty) (string, error) {
	own, err := prompts.ReadFile("prompts/" + string(d) + ".md")
	if err != nil {
		return "", fmt.Errorf("there are no instructions for %s", d)
	}
	name := "prompts/common.md"
	if !slices.Contains(m.PlanDuties, d) && d != m.Vet {
		name = "prompts/common_code.md"
	}
	common, err := prompts.ReadFile(name)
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
		"pattern?": text("only names like this, for example *.md or docs/**/*.txt"),
	})},
	{Name: "read_file", Description: "Read a file of the project. Lines are numbered.", Schema: shape(object{
		"path":   text("the file"),
		"from?":  number("the first line to read; 1 if left out"),
		"lines?": number("how many lines; 2000 if left out"),
	})},
	{Name: "search", Description: "Find the lines in the project's files that match a regular expression (RE2 syntax).", Schema: shape(object{
		"regex":    text("what to look for"),
		"path?":    text("only under this folder"),
		"pattern?": text("only in files with names like this, for example *.md"),
	})},
}

// IsFileTool reports whether a tool works on the job's files, and not through the server.
func IsFileTool(name string) bool {
	return slices.ContainsFunc(fileTools, func(t mcp.Tool) bool { return t.Name == name })
}

var changeTools = []mcp.Tool{
	{Name: "write_file", Description: "Write a whole file. Folders are made as needed.", Schema: shape(object{"path": text("the file"), "body": text("everything in it")})},
	{Name: "edit_file", Description: "Replace text in a file. The old text must match exactly, and occur once unless all is set.", Schema: shape(object{
		"path": text("the file"), "old": text("the text to replace"), "new": text("what to put there"), "all?": object{"type": "boolean"},
	})},
	{Name: "remove_file", Description: "Delete a file.", Schema: shape(object{"path": text("the file")})},
}

var runTool = mcp.Tool{Name: "run", Description: "Run a shell command in your folder, in a container without internet, built from the project's recipe. Its tools and dependencies are there, and so are the services that its tests need. It is stopped after 10 minutes.",
	Schema: shape(object{"command": text("for sh")})}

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

// environment adds what an image and its containers are made of to fields.
func environment(fields object) object {
	fields["dockerfile"] = text("builds the environment: the tools, and the dependencies from the inputs")
	fields["inputs"] = list(text("a file of the project"), "the files that the Dockerfile copies in, such as the files that pin dependencies; nothing else of the project is there while it is built")
	fields["env?"] = object{"type": "object", "additionalProperties": object{"type": "string"}, "description": "variables for every command"}
	fields["caches?"] = list(text("an absolute folder of the image"), "folders that commands may write to, such as a build cache; each container gets its own copy of what the image holds there")
	fields["services?"] = list(shape(object{
		"name":   text("the host name that the project reaches it by"),
		"image":  text("the image it runs"),
		"env?":   object{"type": "object", "additionalProperties": object{"type": "string"}},
		"args?":  list(text("an argument"), "arguments for the image"),
		"ready?": list(text("an argument"), "a command in it that succeeds once it is ready"),
	}), "containers that the tests need beside them, such as a database")
	return fields
}

// verdict is what every checker but the auditor hands in.
func verdict(about string) mcp.Tool {
	return mcp.Tool{Description: about, Schema: shape(object{"pass": object{"type": "boolean"}, "reason?": text("needed if it does not pass; at most 150 words. Say what is wrong and where, so that it can be put right")})}
}

// special holds the tools that mean something else for one duty.
var special = map[m.Duty]map[string]mcp.Tool{
	m.Judge: {"submit_verdict": {Description: "Say whether the solution meets the requirement you were given.",
		Schema: shape(object{"pass": object{"type": "boolean"}, "reason": text("what decides it, with the place in the code or the passage; at most 150 words")})}},
	m.CheckDescription: {"submit_verdict": verdict("Say whether every claim in the description is true.")},
	m.Audit: {"submit_tests": {Description: "Hand in your own tests. The first time, hand in your blind tests, at least one for each requirement that can be tested. They are then locked, and you may ask for the solution. After that you may hand in more, aimed at whatever looks weak. Each is one test in a new test file that you wrote. The server runs them.",
		Schema: shape(object{"tests": list(shape(object{
			"requirement": number("the requirement it tests"), "file": text("the test file"), "test": text("the name of the test, as test_one takes it"),
			"stays_true?": object{"type": "boolean", "description": "true if it guards something that already works, and so passes before the feature exists"},
		}), "")})}},
}

func init() {
	add := func(name string, t mcp.Tool) { balto[name] = t }
	add("submit_plan", mcp.Tool{Description: "Hand in the plan. The empty functions are taken from your folder. The code must compile.", Schema: shape(object{
		"interface":    text("the declarations that others will build and test against, with a comment on each that says exactly what it does, and any behaviour that can be seen from outside, such as commands and messages"),
		"approach":     text("how to build it: the files and functions to change, and in which order. Only the builder sees this"),
		"constraints?": text("what the builder must not do, or must keep in mind"),
	})})
	add("submit_split", mcp.Tool{Description: "Instead of a plan: split the piece into smaller ones, each built, tested and landed by itself. Only when one agent cannot do it: see your instructions. Your folder is not used.", Schema: shape(object{
		"reason": text("why one agent cannot do this piece: it is too large to hold, or it has already failed as one piece"),
		"pieces": list(shape(object{
			"title":         text("a short name"),
			"requirements":  list(requirement, "what this piece must do, in words that can be tested without the others"),
			"out_of_scope?": text("what it leaves to other pieces"),
			"after?":        list(number("the number of an earlier piece in this list, from 1"), "the pieces it needs; leave it empty if it can be built beside them"),
		}), "at least two, in order"),
		"cover": list(shape(object{
			"requirement": number("a requirement of this piece"),
			"pieces?":     list(number("the number of a piece in the list"), "the pieces that meet it"),
			"finish?":     object{"type": "boolean", "description": "true if finishing this piece, once its pieces have landed, meets it or helps to"},
		}), "one for each requirement of this piece"),
		"finish": text("what is left to do once the pieces have landed"),
	})})
	add("submit_plan_review", verdict("Accept the plan or the split, or send it back."))
	add("try_environment", mcp.Tool{Description: "Build an image from a Dockerfile, as a recipe would, and run one command in it. The project's files are at /work, read-only, as they are when tests run. Building may use the internet; the command may not.", Schema: shape(environment(object{
		"command": text("for sh, run in /work"),
	}))})
	add("submit_recipe", mcp.Tool{Description: "Hand in how the project is built and tested. It is tried first as the server will try it, and refused with the reason if it does not work.", Schema: shape(object{
		"recipe": shape(environment(object{
			"check?":   text("a quick command, such as formatting, compiling and linting; leave it out if there is none"),
			"test_one": text("runs one test; {file}, {dir} and {name} are filled in, each quoted for the shell"),
			"test_all": text("runs every test of the project"),
			"tests":    list(text("a pattern, such as tests/**/test_*.ext; ** crosses folders, * does not"), "the files that are tests; testers may write only these"),
			"minutes":  number("how long test_all may take, from 1 to 120"),
			"canary": shape(object{
				"file":   text("a new test file that fits the patterns"),
				"source": text("everything in it"),
				"pass":   text("the name of a test in it that passes"),
				"fail":   text("the name of a test in it that fails"),
			}),
		})),
		"failing?": text("only if the project's own check or tests fail on its newest commit, whatever the recipe: what is wrong; at most 150 words"),
	})})
	add("submit_concerns", mcp.Tool{Description: "Finish the check. An empty list says that nothing makes the project unsafe to work on, and work on it begins. Any concern stops all work on it until the user has read it.", Schema: shape(object{
		"concerns": list(shape(object{
			"file":    text("the file or folder it is about, as list_files shows it"),
			"problem": text("what is wrong there, and why it is unsafe; at most 150 words"),
		}), "one for each problem; empty if you found none"),
	})})
	add("submit_tests", mcp.Tool{Description: "Hand in tests from your folder. Hand in the examples first, then the hidden tests. Set done with the last ones. With them in place the project must pass its check, and each must fail on the empty functions.", Schema: shape(object{
		"tests": list(shape(object{
			"requirement": number("the requirement it tests"),
			"kind":        object{"type": "string", "enum": []string{"example", "hidden"}, "description": "the builder sees examples, and they become part of the project. It never sees hidden tests"},
			"file":        text("the test file. Keep examples and hidden tests in different files"),
			"test":        text("the name of the test, as test_one takes it"),
			"stays_true?": object{"type": "boolean", "description": "true if it guards something that already works, and so passes before the feature exists"},
		}), ""),
		"done?": object{"type": "boolean", "description": "true if no more tests will follow"},
	})})
	add("submit_test_check", mcp.Tool{Description: "Finish the check. Name every test that must be set aside; an empty list accepts them all.", Schema: shape(object{
		"set_aside": list(shape(object{"test": number("its id"), "reason": text("what it expects that the spec and the interface do not say; at most 150 words")}), ""),
	})})
	add("submit_result", mcp.Tool{Description: "Hand in your work: everything you changed in your folder. It must pass the project's check.", Schema: shape(object{})})
	add("submit_break", mcp.Tool{Description: "Keep the change that is in your folder now as one way to break a requirement. Your folder is then put back as it was.", Schema: shape(object{
		"requirement": number("the requirement it breaks"),
		"why":         text("what goes wrong, in a sentence"),
		"proof_file":  text("a new test file that you wrote"),
		"proof_test":  text("a test in it that passes on the working solution, and fails with your change"),
	})})
	add("submit_wrong_answers", mcp.Tool{Description: "Finish, and hand in all the changes you kept. There must be at least one for each requirement that can be tested.", Schema: shape(object{})})
	add("submit_ruling", mcp.Tool{Description: "Rule on every test you were given.", Schema: shape(object{
		"rulings": list(shape(object{
			"test":   number("its id"),
			"fault":  object{"type": "string", "enum": []string{"test", "impl"}, "description": "test if the test is wrong, impl if the solution is"},
			"quote":  text("the exact words of the spec that decide it, copied letter by letter"),
			"reason": text("at most 200 words"),
		}), ""),
	})})
	add("get_solution", mcp.Tool{Description: "Get the solution, QA's tests, open objections, and how your own tests went. The solution is put in your folder. Call it again while own_tests_running is true.", Schema: shape(object{})})
	add("submit_verdict", mcp.Tool{Description: "Finish the audit. A pass must prove every requirement. A failure needs an objection, or one of your own tests that the solution fails.", Schema: shape(object{
		"pass":    object{"type": "boolean"},
		"reason?": text("a summary; at most 150 words"),
		"evidence?": list(shape(object{
			"requirement": number("the requirement"),
			"tests?":      list(object{"type": "integer"}, "ids of tests that passed on this solution and prove it"),
			"judgement?":  text("for a requirement that no test can check: why it is met"),
		}), "one for each requirement, if it passes"),
		"objections?": list(text("something that is wrong, and where; at most 150 words"), "if it fails for more than a failing test"),
		"closes?":     list(shape(object{"objection": number("its id"), "evidence": text("what shows that it has been dealt with")}), "open objections that no longer hold"),
	})})
	add("submit_description", mcp.Tool{Description: "Hand in the description.", Schema: shape(object{
		"summary": text("at most 30 words: what this is"), "body": text("at most 250 words: what it does, how to use it, its limits, and anything surprising"),
	})})
	add("report_mismatch", mcp.Tool{Description: "Instead of a description: report that a name or comment in the solution says something that the code does not do. The work then goes back to the builder.", Schema: shape(object{
		"reason": text("which name or comment, where, and what the code really does; at most 150 words"),
	})})
}

var toolsFor = map[m.Duty][]string{
	m.Design:           {"get_piece", "submit_plan", "submit_split", "+change", "+run"},
	m.PlanReview:       {"get_piece", "submit_plan_review"},
	m.Tests:            {"get_piece", "submit_tests", "+change", "+run"},
	m.CheckTests:       {"get_piece", "submit_test_check"},
	m.Build:            {"get_piece", "submit_result", "+change", "+run"},
	m.WrongAnswers:     {"get_piece", "submit_break", "submit_wrong_answers", "+change", "+run"},
	m.Ruling:           {"get_piece", "submit_ruling", "+run"},
	m.Audit:            {"get_piece", "submit_tests", "get_solution", "submit_verdict", "+change", "+run"},
	m.Judge:            {"get_piece", "submit_verdict", "+run"},
	m.Describe:         {"get_piece", "submit_description", "report_mismatch"},
	m.CheckDescription: {"get_piece", "submit_verdict", "+run"},
	m.Setup:            {"get_piece", "try_environment", "submit_recipe"},
	m.Vet:              {"get_piece", "submit_concerns"},

	m.Plan:         {"get_piece", "get_project", "update_spec", "send_message", "say_ready"},
	m.CheckSpec:    {"get_piece", "submit_spec_check"},
	m.Analyse:      {"get_piece", "get_project", "submit_changes"},
	m.CheckChanges: {"get_piece", "submit_change_check"},
}

// Tools returns the tools for a duty.
func Tools(d m.Duty) []mcp.Tool {
	var all []mcp.Tool
	for _, name := range toolsFor[d] {
		switch name {
		case "+change":
			all = append(all, changeTools...)
			continue
		case "+run":
			all = append(all, runTool)
			continue
		}
		t, ok := special[d][name]
		if !ok {
			t = balto[name]
		}
		t.Name = name
		all = append(all, t)
	}
	return append(all, fileTools...)
}
