package astfe

import (
	"strings"

	"github.com/odvcencio/gotreesitter/grammars/ruby"
)

func init() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "ruby",
		Extensions: []string{".rb", ".rake"},
		LanguageFn: ruby.Language,
		ClassTypes: map[string]DeclKind{
			"class":  DeclClass,
			"module": DeclModule,
		},
		FunctionTypes: map[string]bool{
			"method":           true,
			"singleton_method": true,
		},
		CallTypes: map[string]bool{
			"call": true,
		},
		FunctionBoundaryTypes: map[string]bool{
			"method":           true,
			"singleton_method": true,
		},
		BranchTypes: map[string]string{
			"if":     "if",
			"unless": "if",
			"else":   "else",
			"when":   "case",
			"rescue": "catch",
		},
		SwitchTypes: map[string]bool{"case": true},
		CaseTypes:   map[string]bool{"when": true},
		BinaryExprTypes: map[string]bool{
			"binary": true,
		},
		NameField:         "name",
		NameFallbackTypes: []string{"constant", "scope_resolution", "identifier"},
		CallFunctionField: "method",
		CallObjectField:   "receiver",
		CallArgsField:     "arguments",
		SwitchValueField:  "value",
		SanitizeName:      sanitizeRubyName,
		ClassifyEffect:    rubyClassifyEffect,
		IsTxClosure: func(callee, recv string) bool {
			return callee == "transaction"
		},
	})
}

func sanitizeRubyName(name string) string {
	switch {
	case strings.HasSuffix(name, "!"):
		return name[:len(name)-1] + "_bang"
	case strings.HasSuffix(name, "?"):
		return name[:len(name)-1] + "_pred"
	case strings.HasSuffix(name, "="):
		return name[:len(name)-1] + "_eq"
	default:
		return name
	}
}

func rubyClassifyEffect(cf *CallFact, f *FileFacts) {
	cl := strings.ToLower(cf.Callee)
	rl := strings.ToLower(cf.Receiver)

	if (cl == "require" || cl == "require_relative") && len(cf.ArgLits) > 0 {
		f.Imports = append(f.Imports, ImportFact{
			File:    f.Path,
			Line:    cf.Line,
			RawPath: cf.ArgLits[0],
		})
		return
	}
	if (cl == "get" || cl == "post" || cl == "put" || cl == "patch" || cl == "delete") && len(cf.ArgLits) > 0 && strings.HasPrefix(cf.ArgLits[0], "/") {
		f.Entrypoints = append(f.Entrypoints, EntrypointFact{
			Kind:      "http",
			Method:    strings.ToUpper(cl),
			Path:      cf.ArgLits[0],
			HandlerID: cf.CallerID,
			File:      f.Path,
			Line:      cf.Line,
		})
		return
	}
	if cl == "perform_async" || cl == "perform_later" || cl == "perform_in" {
		cf.Effect = EffectQueueEnqueue
		cf.Gateway = "queue"
		f.Sinks = append(f.Sinks, SinkFact{Sink: "queue:enqueue", Title: "queue:enqueue", Plain: "Sidekiq/ActiveJob enqueue", CallerID: cf.CallerID, File: f.Path, Line: cf.Line})
		return
	}
	if cl == "save_bang" || cl == "create_bang" || cl == "update_bang" || cl == "destroy_bang" {
		cf.Effect = EffectDBWrite
		cf.Gateway = "postgres"
		f.Sinks = append(f.Sinks, SinkFact{Sink: "pg:exec", Title: "pg:exec", Plain: "ActiveRecord write", CallerID: cf.CallerID, File: f.Path, Line: cf.Line})
		return
	}
	if (cl == "now" || cl == "current") && strings.Contains(rl, "time") {
		cf.Effect = EffectClockWall
		cf.Gateway = "clock"
	}
}
