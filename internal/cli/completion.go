package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// completionShells are the supported shells, in the order the usage text lists
// them.
var completionShells = []string{"bash", "zsh", "fish", "powershell"}

// completionWords returns the command words and flags a completion script offers.
// They are derived from the live tables (commands, boolFlags, valueFlags) rather
// than hand-listed, so a new flag or command appears in completions without
// anyone remembering to update a second list — the drift problem this package
// avoids everywhere else.
func completionWords() (cmds, flags []string) {
	for word := range commands {
		cmds = append(cmds, word)
	}
	sort.Strings(cmds)
	for f := range boolFlags {
		flags = append(flags, "--"+f)
	}
	for f := range valueFlags {
		flags = append(flags, "--"+f)
	}
	sort.Strings(flags)
	return cmds, flags
}

// completionCacheActions are the positional arguments `cache` accepts, derived
// from the same switch normalize validates.
var completionCacheActions = []string{"info", "clear", "prune"}

// runCompletion prints a completion script for the requested shell (or the one
// implied by the environment). It writes to stdout so `eval "$(rnv completion
// bash)"` and `rnv completion zsh > _rnv` both work.
func (a *App) runCompletion(opt Options) int {
	shell := opt.Shell
	if shell == "" {
		shell = detectShell()
	}
	switch shell {
	case "bash", "zsh", "fish", "powershell":
	default:
		a.errorf("rnv: unsupported shell %q; supported: %s", shell, strings.Join(completionShells, ", "))
		return ExitUsage
	}
	fmt.Fprint(a.Stdout, completionScript(shell))
	return ExitOK
}

// detectShell infers the shell from $SHELL (the login shell on Unix-like hosts).
// On Windows $SHELL is usually unset; PowerShell is the practical default there.
func detectShell() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		switch base := strings.ToLower(filepath.Base(sh)); base {
		case "bash", "zsh", "fish":
			return base
		case "pwsh", "powershell":
			return "powershell"
		}
	}
	if os.PathSeparator == '\\' {
		return "powershell"
	}
	return "bash"
}

// completionScript builds the script for one shell. Every variant lists the same
// vocabulary: the command words, the flags, the cache actions and the completion
// shells, so all four stay in step.
func completionScript(shell string) string {
	cmds, flags := completionWords()
	cmdList := strings.Join(cmds, " ")
	cacheList := strings.Join(completionCacheActions, " ")
	shellList := strings.Join(completionShells, " ")

	switch shell {
	case "bash":
		return fmt.Sprintf(`# bash completion for rnv — add to ~/.bashrc:
#   eval "$(rnv completion bash)"
_rnv_complete() {
    local cur prev
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"
    case "$prev" in
        --profile)
            COMPREPLY=( $(compgen -W "results bench progress full" -- "$cur") ); return 0 ;;
        --format)
            COMPREPLY=( $(compgen -W "text json llm" -- "$cur") ); return 0 ;;
        --findings)
            COMPREPLY=( $(compgen -W "failed all" -- "$cur") ); return 0 ;;
        --cache-dir|--out|--output|--job|--repo|--branch|--commit|--workflow|--event|--keep|--drop|--grep|--token|--base-url|--target)
            return 0 ;;
        cache)
            COMPREPLY=( $(compgen -W "%s" -- "$cur") ); return 0 ;;
        completion)
            COMPREPLY=( $(compgen -W "%s" -- "$cur") ); return 0 ;;
    esac
    case "$prev" in
        --poll-interval|--timeout|--context|--limit|--attempt|--concurrency|--max-log-bytes|--max-output-bytes|--max-size|--max-age)
            return 0 ;;
    esac
    if [[ "$cur" == -* ]]; then
        COMPREPLY=( $(compgen -W "%s" -- "$cur") )
    else
        COMPREPLY=( $(compgen -W "%s %s" -- "$cur") )
    fi
}
complete -F _rnv_complete rnv
`, cacheList, shellList, strings.Join(flags, " "), cmdList, cacheList)

	case "zsh":
		flagLines := make([]string, 0, len(flags))
		for _, f := range flags {
			flagLines = append(flagLines, "        '"+f+"'")
		}
		return fmt.Sprintf(`#compdef rnv — add to ~/.zshrc:
#   fpath=(~/.zsh/completions $fpath); rnv completion zsh > ~/.zsh/completions/_rnv
_rnv() {
    local -a commands flags
    commands=(%s)
    flags=(
%s
    )
    _arguments -C \
        '1: :->cmd' \
        '*::arg:->args' \
        '*:argument:->flags'
    case $state in
        cmd)
            _describe 'command' commands
            compadd -- $flags
            ;;
        *)
            compadd -- $flags
            ;;
    esac
}
compdef _rnv rnv
`, quoteWords(cmds), strings.Join(flagLines, "\n"))

	case "fish":
		var b strings.Builder
		b.WriteString("# fish completion for rnv — add to ~/.config/fish/completions/rnv.fish:\n")
		b.WriteString("#   rnv completion fish > ~/.config/fish/completions/rnv.fish\n")
		fmt.Fprintf(&b, "complete -c rnv -f -n '__fish_use_subcommand' -a '%s'\n", cmdList)
		for _, f := range flags {
			fmt.Fprintf(&b, "complete -c rnv -l '%s'\n", strings.TrimPrefix(f, "--"))
		}
		fmt.Fprintf(&b, "complete -c rnv -n '__fish_seen_subcommand_from cache' -a '%s'\n", cacheList)
		fmt.Fprintf(&b, "complete -c rnv -n '__fish_seen_subcommand_from completion' -a '%s'\n", shellList)
		fmt.Fprintf(&b, "complete -c rnv -l profile -x -a 'results bench progress full'\n")
		fmt.Fprintf(&b, "complete -c rnv -l format -x -a 'text json llm'\n")
		fmt.Fprintf(&b, "complete -c rnv -l findings -x -a 'failed all'\n")
		return b.String()

	case "powershell":
		quoted := make([]string, 0, len(cmds)+len(flags))
		for _, w := range cmds {
			quoted = append(quoted, "'"+w+"'")
		}
		for _, f := range flags {
			quoted = append(quoted, "'"+f+"'")
		}
		return fmt.Sprintf(`# PowerShell completion for rnv — add to $PROFILE:
#   rnv completion powershell | Out-String | Invoke-Expression
Register-ArgumentCompleter -Native -CommandName rnv -ScriptBlock {
    param($wordToComplete, $commandAst, $cursorPosition)
    $words = @(%s)
    $cache = @(%s)
    $shells = @(%s)
    $tokens = $commandAst.CommandElements | ForEach-Object { $_.ToString() }
    if ($tokens.Count -ge 2 -and $tokens[1] -eq 'cache') {
        $words = $cache
    } elseif ($tokens.Count -ge 2 -and $tokens[1] -eq 'completion') {
        $words = $shells
    }
    $words | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
        [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterValue', $_)
    }
}
`, strings.Join(quoted, ", "), quoteWords(completionCacheActions), quoteWords(completionShells))
	}
	return ""
}

// quoteWords single-quotes each word for the completion scripts.
func quoteWords(words []string) string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = "'" + w + "'"
	}
	return strings.Join(out, " ")
}
