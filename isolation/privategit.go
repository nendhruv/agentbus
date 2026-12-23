package isolation

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// privateGitProgram is the git the private repo runs (gitshadow.go,
// gitwork.go, nested.go): AgentBus's own, from its tools bundle, once the
// runner names it (UsePrivateGit), else "git" from PATH, as before. Only the
// private repo and its checkpoints run it. The close of a worktree an older
// version made (git.go) runs the person's git in their repository, and the
// agent's git in its wall is the agent's.
var privateGitProgram atomic.Pointer[privateGitTool]

type privateGitTool struct {
	program string
	env     []string
}

// UsePrivateGit has the private repo run program, with env added to its
// environment (the bundle's GIT_EXEC_PATH and the like; wall.Git). A runner
// calls it once, before it opens a copy.
func UsePrivateGit(program string, env []string) {
	privateGitProgram.Store(&privateGitTool{program: program, env: append([]string(nil), env...)})
}

// privateGit is the command that runs the private repo's git with args. Its
// caller sets its Env from sealedGitEnv, which carries the program's own
// variables.
func privateGit(ctx context.Context, args ...string) *exec.Cmd {
	program := "git"
	if t := privateGitProgram.Load(); t != nil {
		program = t.program
	}
	return exec.CommandContext(ctx, program, args...)
}

// privateGitEnv is the variables the private repo's git program needs of
// its own, none for the git on PATH.
func privateGitEnv() []string {
	if t := privateGitProgram.Load(); t != nil {
		return t.env
	}
	return nil
}

// gitVersions holds each git program's version, read once a process.
var gitVersions sync.Map // program -> [2]int

// privateGitAtLeast says whether the private repo's git is major.minor or
// later. A version it cannot read counts as older.
func (s *Space) privateGitAtLeast(ctx context.Context, major, minor int) bool {
	return privateGitAtLeast(ctx, major, minor)
}

// privateGitAtLeast is Space.privateGitAtLeast for code that has no space.
// git --version reads no repo, so no folder is named to it and none is made
// for it: the private repo's arguments, asked of an empty Space, made
// .isolation/no-work in the process's own folder.
func privateGitAtLeast(ctx context.Context, major, minor int) bool {
	cmd := privateGit(ctx, "--version")
	v, ok := gitVersions.Load(cmd.Path)
	if !ok {
		cmd.Env = sealedGitEnv()
		out, err := cmd.Output()
		if err != nil {
			return false // not kept: the next call asks again
		}
		v, _ = gitVersions.LoadOrStore(cmd.Path, parseGitVersion(string(out)))
	}
	got := v.([2]int)
	return got[0] > major || got[0] == major && got[1] >= minor
}

// parseGitVersion reads major and minor from git --version's line ("git
// version 2.37.1 (Apple Git-137.1)"), or 0, 0.
func parseGitVersion(line string) [2]int {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "git version ")
	if !ok {
		return [2]int{}
	}
	words := strings.Fields(rest)
	if len(words) == 0 {
		return [2]int{}
	}
	f := strings.SplitN(words[0], ".", 3)
	if len(f) < 2 {
		return [2]int{}
	}
	maj, e1 := strconv.Atoi(f[0])
	min, e2 := strconv.Atoi(f[1])
	if e1 != nil || e2 != nil {
		return [2]int{}
	}
	return [2]int{maj, min}
}
