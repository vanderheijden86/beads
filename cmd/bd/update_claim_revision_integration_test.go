//go:build cgo

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestProxiedServerClaimRevisionParity keeps the claim's eligibility check
// inside the same transaction as the revision and the companion patch.
func TestProxiedServerClaimRevisionParity(t *testing.T) {
	requireSharedProxiedServer(t)
	bd := buildEmbeddedBD(t)
	for _, env := range newCrossModeEnvs(t, bd, "crd", "crp") {
		t.Run(env.mode, func(t *testing.T) {
			claimRevisionCases(t, env)
		})
	}
}

func claimRevisionCases(t *testing.T, env crossModeEnv) {
	t.Helper()
	run := func(t *testing.T, want int, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, env.bd, args...)
		cmd.Dir, cmd.Env = env.dir, env.env
		cmd.WaitDelay = time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || ctx.Err() != nil {
				t.Fatalf("bd %v: %v, deadline=%v\n%s", args, err, ctx.Err(), stderr.String())
			}
			code = exit.ExitCode()
		}
		if code != want {
			t.Fatalf("bd %v: exit %d, want %d\nstdout: %s\nstderr: %s", args, code, want, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	read := func(t *testing.T, id string) map[string]any {
		t.Helper()
		var rows []map[string]any
		if err := json.Unmarshal([]byte(run(t, 0, "show", id, "--json")), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("show: error=%v rows=%v", err, rows)
		}
		return rows[0]
	}
	revision := func(t *testing.T, row map[string]any) string {
		t.Helper()
		value, ok := row["revision"].(string)
		if !ok || value == "" {
			t.Fatalf("revision is not an opaque string: %v", row["revision"])
		}
		return value
	}
	create := func(t *testing.T) string {
		t.Helper()
		id := strings.TrimSpace(run(t, 0, "create", "--silent", "--title", "Revision claim fixture", "--description", "Synthetic local claim test."))
		run(t, 0, "update", id, "--metadata", `{"foreign":"keep","work_state":"queued"}`, "--add-label", "queued", "--add-label", "foreign")
		return id
	}
	claim := func(id, token string) []string {
		return []string{"update", id, "--actor", "claim-agent", "--claim", "--if-revision", token,
			"--metadata", `{"work_state":{"generation":"one","stage":"running"}}`,
			"--remove-label", "queued", "--add-label", "running"}
	}
	unchanged := func(t *testing.T, id string, before map[string]any) {
		t.Helper()
		if after := read(t, id); !reflect.DeepEqual(before, after) {
			t.Fatalf("refusal changed the issue\nbefore: %v\nafter: %v", before, after)
		}
	}

	t.Run("claim patch and replay", func(t *testing.T) {
		id := create(t)
		before := read(t, id)
		args := claim(id, revision(t, before))
		run(t, 0, args...)
		after := read(t, id)
		if after["status"] != "in_progress" || after["assignee"] != "claim-agent" {
			t.Fatalf("claim did not land: %v", after)
		}
		wantMetadata := map[string]any{"foreign": "keep", "work_state": map[string]any{"generation": "one", "stage": "running"}}
		if !reflect.DeepEqual(after["metadata"], wantMetadata) {
			t.Fatalf("metadata = %v, want %v", after["metadata"], wantMetadata)
		}
		if !reflect.DeepEqual(after["labels"], []any{"foreign", "running"}) {
			t.Fatalf("labels = %v, want foreign and running", after["labels"])
		}
		run(t, 13, args...)
		unchanged(t, id, after)
	})
	t.Run("stale decision", func(t *testing.T) {
		id := create(t)
		token := revision(t, read(t, id))
		run(t, 0, "update", id, "--metadata", `{"work_state":"cancelled"}`)
		before := read(t, id)
		run(t, 13, claim(id, token)...)
		unchanged(t, id, before)
	})
	t.Run("blocker after decision", func(t *testing.T) {
		id, blocker := create(t), create(t)
		token := revision(t, read(t, id))
		run(t, 0, "dep", "add", id, blocker)
		before := read(t, id)
		if revision(t, before) != token {
			t.Fatal("dependency minted a revision; this fixture must exercise the claim eligibility check")
		}
		run(t, 1, claim(id, token)...)
		unchanged(t, id, before)
	})
	t.Run("claim rollback", func(t *testing.T) {
		id := create(t)
		before := read(t, id)
		// A foreign-prefix target is a permitted external reference. The
		// missing parent must belong to this database to fail its foreign key.
		prefix, _, _ := strings.Cut(id, "-")
		args := append(claim(id, revision(t, before)), "--parent", prefix+"-missing")
		run(t, 1, args...)
		unchanged(t, id, before)
	})
	t.Run("claim without companion patch", func(t *testing.T) {
		id := create(t)
		token := revision(t, read(t, id))
		args := []string{"update", id, "--actor", "claim-agent", "--claim", "--if-revision", token}
		run(t, 0, args...)
		after := read(t, id)
		if after["status"] != "in_progress" || after["assignee"] != "claim-agent" {
			t.Fatalf("claim without patch did not land: %v", after)
		}
		run(t, 13, args...)
		unchanged(t, id, after)
	})
	t.Run("competing claims", func(t *testing.T) {
		id := create(t)
		token := revision(t, read(t, id))
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		type contender struct {
			actor          string
			cmd            *exec.Cmd
			stdout, stderr bytes.Buffer
		}
		contenders := []*contender{{actor: "claim-one"}, {actor: "claim-two"}}
		for _, contender := range contenders {
			payload, err := json.Marshal(map[string]any{"work_state": map[string]any{"generation": contender.actor, "stage": "running"}})
			if err != nil {
				t.Fatal(err)
			}
			contender.cmd = exec.CommandContext(ctx, env.bd, "update", id, "--actor", contender.actor,
				"--claim", "--if-revision", token, "--metadata", string(payload),
				"--remove-label", "queued", "--add-label", "running")
			contender.cmd.Dir, contender.cmd.Env = env.dir, env.env
			contender.cmd.WaitDelay = time.Second
			contender.cmd.Stdout, contender.cmd.Stderr = &contender.stdout, &contender.stderr
			if err := contender.cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if contender.cmd.ProcessState == nil {
					_ = contender.cmd.Process.Kill()
					_ = contender.cmd.Wait()
				}
			})
		}
		winner, refused := "", 0
		for _, contender := range contenders {
			err := contender.cmd.Wait()
			if err == nil {
				if winner != "" {
					t.Fatal("both claims succeeded with one expected revision")
				}
				winner = contender.actor
			} else {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 13 || ctx.Err() != nil {
					t.Fatalf("competing claim: %v, deadline=%v\n%s", err, ctx.Err(), contender.stderr.String())
				}
				refused++
			}
		}
		if winner == "" || refused != 1 {
			t.Fatalf("winner=%q refused=%d, want one of each", winner, refused)
		}
		after := read(t, id)
		wantMetadata := map[string]any{"foreign": "keep", "work_state": map[string]any{"generation": winner, "stage": "running"}}
		if after["assignee"] != winner || after["status"] != "in_progress" || !reflect.DeepEqual(after["metadata"], wantMetadata) || !reflect.DeepEqual(after["labels"], []any{"foreign", "running"}) {
			t.Fatalf("claim and patch do not name the same winner: %v", after)
		}
	})
	for _, guard := range []string{"--if-assignee", "--if-status"} {
		t.Run("claim refuses "+guard, func(t *testing.T) {
			id := create(t)
			before := read(t, id)
			value := ""
			if guard == "--if-status" {
				value = "open"
			}
			run(t, 1, append(claim(id, revision(t, before)), guard, value)...)
			unchanged(t, id, before)
		})
	}
}
