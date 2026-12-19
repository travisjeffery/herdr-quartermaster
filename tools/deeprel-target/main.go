package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

type argMap map[string]string

func (m argMap) String() string {
	var parts []string
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ",")
}

func (m argMap) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return fmt.Errorf("invalid --arg %q (want key=value)", v)
	}
	m[strings.TrimSpace(k)] = val
	return nil
}

type stepInput struct {
	mode       string
	op         string
	key        string
	value      string
	generation int64
	path       string
	bytes      int
	count      int
	args       argMap
}

func main() {
	// Dispatch internal self-exec helpers before standard flag parsing.
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "--internal-stub-pi":
			rest := os.Args[2:]
			if len(rest) > 0 && rest[0] == "--" {
				rest = rest[1:]
			}
			os.Exit(runStubPi(rest))
		case "--internal-stub-tasks":
			rest := os.Args[2:]
			if len(rest) > 0 && rest[0] == "--" {
				rest = rest[1:]
			}
			os.Exit(runStubTasks(rest))
		}
	}

	var (
		internalGuard = flag.Bool("internal-guard", false, "internal sandbox watchdog")
		mode          = flag.String("mode", "fixed", "execution mode: buggy or fixed")
		op            = flag.String("op", "", "scenario operation")
		key           = flag.String("key", "", "operation key (task id, request id, or input id)")
		value         = flag.String("value", "", "operation value (prompt text, decision, or payload)")
		generation    = flag.Int64("generation", 0, "optional generation value")
		pathFlag      = flag.String("path", "", "optional path argument")
		bytesFlag     = flag.Int("bytes", 0, "optional byte count argument")
		countFlag     = flag.Int("count", 0, "optional count argument")
		qmBinFlag     = flag.String("qm-bin", "", "optional path to prebuilt quartermaster binary")
		bridgeBinFlag = flag.String("bridge-bin", "", "optional path to prebuilt desk HTTP bridge binary")
	)
	extra := make(argMap)
	flag.Var(extra, "arg", "extra key=value step arguments")
	flag.Parse()

	if *internalGuard {
		runGuardProcess(*pathFlag, *countFlag, *value)
		return
	}

	if v := extra["qm_bin"]; v != "" && *qmBinFlag == "" {
		*qmBinFlag = v
	}
	if v := extra["bridge_bin"]; v != "" && *bridgeBinFlag == "" {
		*bridgeBinFlag = v
	}

	env, err := newSandboxEnv(
		os.Getenv("DEEPREL_STATE_DIR"),
		os.Getenv("DEEPREL_CONTROL_DIR"),
		*qmBinFlag,
		*bridgeBinFlag,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "deeprel-target env: %v\n", err)
		os.Exit(1)
	}

	in := stepInput{
		mode:       *mode,
		op:         *op,
		key:        *key,
		value:      *value,
		generation: *generation,
		path:       *pathFlag,
		bytes:      *bytesFlag,
		count:      *countFlag,
		args:       extra,
	}

	if err := dispatchStep(env, in); err != nil {
		fmt.Fprintf(os.Stderr, "deeprel-target %s error: %v\n", in.op, err)
		os.Exit(1)
	}
}

func dispatchStep(env *sandboxEnv, in stepInput) error {
	switch in.op {
	case "noop":
		return nil
	case "observe":
		return writeObservation(env, in.mode, os.Getenv("DEEPREL_OBSERVATION_FILE"))

	// Subsystem A: quartermaster pi-rpc workers
	case "rpc_init":
		return opRPCInit(env, in)
	case "rpc_start":
		return opRPCStart(env, in)
	case "rpc_tell":
		return opRPCTell(env, in)
	case "rpc_tell_conflict":
		return opRPCTellConflict(env, in)
	case "rpc_status":
		return opRPCStatus(env, in)
	case "rpc_output":
		return opRPCOutput(env, in)
	case "rpc_kill":
		return opRPCKill(env, in)
	case "rpc_release_eof":
		return opRPCReleaseEOF(env, in)
	case "rpc_stop":
		return opRPCStop(env, in)
	case "rpc_epipe":
		return opRPCEPIPE(env, in)
	case "rpc_plant_stale_socket":
		return opRPCPlantStaleSocket(env, in)
	case "rpc_check_torn_metadata":
		return opRPCCheckTornMetadata(env, in)

	// Subsystem B: quartermaster desk daemon + /inbox/desk/* HTTP/SSE
	case "desk_init":
		return opDeskInit(env, in)
	case "desk_start":
		return opDeskStart(env, in)
	case "desk_submit":
		return opDeskSubmit(env, in)
	case "desk_submit_conflict":
		return opDeskSubmitConflict(env, in)
	case "desk_status":
		return opDeskStatus(env, in)
	case "desk_snapshot":
		return opDeskSnapshot(env, in)
	case "desk_sse_reconnect":
		return opDeskSSEReconnect(env, in)
	case "desk_reconcile":
		return opDeskReconcile(env, in)
	case "desk_kill":
		return opDeskKill(env, in)
	case "desk_epipe":
		return opDeskEPIPE(env, in)
	case "desk_plant_stale_socket":
		return opDeskPlantStaleSocket(env, in)
	case "desk_stop":
		return opDeskStop(env, in)
	case "desk_check_torn_store":
		return opDeskCheckTornStore(env, in)
	case "desk_check_transcript":
		return opDeskCheckTranscript(env, in)

	default:
		return fmt.Errorf("unknown op %q", in.op)
	}
}
