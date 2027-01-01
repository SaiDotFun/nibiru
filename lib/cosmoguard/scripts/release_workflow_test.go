package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func cosmoguardWorkflowJobs(t *testing.T) map[string]yaml.Node {
	t.Helper()
	raw, err := os.ReadFile("../../../.github/workflows/cosmoguard.yml")
	require.NoError(t, err)
	var root struct {
		Jobs map[string]yaml.Node `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &root))
	return root.Jobs
}

func TestCosmoguardImagePushesArchitecturesByDigest(t *testing.T) {
	build := cosmoguardWorkflowJobs(t)["build"]
	var job struct {
		Steps []struct {
			ID   string            `yaml:"id"`
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	}
	require.NoError(t, build.Decode(&job))
	for _, step := range job.Steps {
		if step.ID == "image" {
			require.NotContains(t, step.With, "tags", "only the manifest job can publish tags")
			require.ElementsMatch(t,
				[]string{"type=image", "name=${{ env.IMAGE }}", "push-by-digest=true", "name-canonical=true", "push=true"},
				strings.Split(step.With["outputs"], ","))
			return
		}
	}
	t.Fatal("missing architecture build step")
}

func TestCosmoguardImagePublishGate(t *testing.T) {
	jobs := cosmoguardWorkflowJobs(t)
	type publishJob struct {
		Needs []string `yaml:"needs"`
		If    string   `yaml:"if"`
		Steps []struct {
			Run string `yaml:"run"`
		} `yaml:"steps"`
	}
	job := func(name string) publishJob {
		t.Helper()
		node, ok := jobs[name]
		require.True(t, ok, "missing %s job", name)
		var parsed publishJob
		require.NoError(t, node.Decode(&parsed))
		return parsed
	}

	t.Run("every write depends on the gate", func(t *testing.T) {
		build := job("build")
		require.Contains(t, build.Needs, "release-tag")
		require.Contains(t, build.If, "needs.release-tag.outputs.publish == 'true'")
		require.Contains(t, job("merge").Needs, "build")
		require.Contains(t, job("merge").Needs, "bounded-l2")
		require.Contains(t, job("merge").If, "github.ref == 'refs/heads/main' || needs.bounded-l2.result == 'success'")
	})

	gate := job("release-tag")
	var script string
	for _, step := range gate.Steps {
		if step.Run != "" {
			script = step.Run
		}
	}
	require.NotEmpty(t, script)
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=CosmoGuard Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", "--initial-branch=main")
	git("commit", "--allow-empty", "-m", "main")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	git("commit", "--allow-empty", "-m", "unmerged")
	git("branch", "unmerged")
	git("reset", "--keep", "origin/main")

	for _, tc := range []struct {
		name, event, repo, ref  string
		offMain, publish, fails bool
	}{
		{name: "main push", event: "push", ref: "refs/heads/main", publish: true},
		{name: "release", event: "push", ref: "refs/tags/lib/cosmoguard/v6.2.0", publish: true},
		{name: "prerelease", event: "push", ref: "refs/tags/lib/cosmoguard/v6.2.0-rc.1", publish: true},
		{name: "malformed release", event: "push", ref: "refs/tags/lib/cosmoguard/v06.2.0", fails: true},
		{name: "unmerged release", event: "push", ref: "refs/tags/lib/cosmoguard/v6.2.0", offMain: true, fails: true},
		{name: "unrelated manual tag", event: "workflow_dispatch", ref: "refs/tags/v2.25.0"},
		{name: "release manual dispatch", event: "workflow_dispatch", ref: "refs/tags/lib/cosmoguard/v6.2.0"},
		{name: "main manual dispatch", event: "workflow_dispatch", ref: "refs/heads/main"},
		{name: "pull request", event: "pull_request", ref: "refs/pull/3035/merge"},
		{name: "other repository", event: "push", repo: "other/nibiru", ref: "refs/heads/main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := "main"
			if tc.offMain {
				branch = "unmerged"
			}
			git("checkout", branch)
			output := filepath.Join(t.TempDir(), "output")
			require.NoError(t, os.WriteFile(output, nil, 0o600))
			if tc.repo == "" {
				tc.repo = "SaiDotFun/nibiru"
			}
			refName := strings.SplitN(tc.ref, "/", 3)[2]
			cmd := exec.Command("bash", "-e", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(cmd.Environ(), "GITHUB_EVENT_NAME="+tc.event, "GITHUB_REPOSITORY="+tc.repo,
				"GITHUB_REF="+tc.ref, "GITHUB_REF_NAME="+refName, "GITHUB_OUTPUT="+output)
			log, err := cmd.CombinedOutput()
			if tc.fails {
				require.Error(t, err, "%s", log)
			} else {
				require.NoError(t, err, "%s", log)
			}
			value, err := os.ReadFile(output)
			require.NoError(t, err)
			require.Equal(t, tc.publish, strings.Contains(string(value), "publish=true\n"))
		})
	}
}
