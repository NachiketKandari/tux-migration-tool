package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type cmdOutcome int

const (
	cmdOK cmdOutcome = iota
	cmdCancelled
	cmdTimeout
	cmdFailed
)

const maxAxesTextBytes = 256 << 10

func (s *Server) runOp(j *job, op *jobOp) {
	defer op.cancel()
	defer func() {
		j.mu.Lock()
		if j.op == op {
			j.op = nil
		}
		j.mu.Unlock()
		close(op.done)
	}()

	select {
	case s.sem <- struct{}{}:
	case <-op.ctx.Done():
		s.finalizeCancelled(j, op)
		return
	}
	defer func() { <-s.sem }()

	if op.ctx.Err() != nil {
		s.finalizeCancelled(j, op)
		return
	}

	timeout := time.Duration(s.cfg.Server.JobTimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(op.ctx, timeout)
	defer cancel()

	switch op.kind {
	case opKindAuto:
		s.runAutoOp(ctx, op)
	case opKindDraft:
		s.runDraftOp(ctx, op)
	case opKindConvert:
		s.runConvertOp(ctx, op)
	default:
		s.finalizeFailed(j, op, "unsupported job operation")
	}
}

func (s *Server) runEngineCmd(ctx context.Context, op *jobOp, phase string, llmRequested bool, capture bool, args []string) (engineResult, cmdOutcome, string) {
	j := op.job
	res, err := s.execEngine(ctx, j, phase, llmRequested, capture, args)
	if err == nil {
		if op.ctx.Err() != nil {
			return res, cmdCancelled, "cancelled"
		}
		return res, cmdOK, ""
	}
	if op.ctx.Err() != nil {
		return res, cmdCancelled, "cancelled"
	}
	if ctx.Err() == context.DeadlineExceeded {
		return res, cmdTimeout, fmt.Sprintf("job timed out after %d seconds", s.cfg.Server.JobTimeoutSeconds)
	}
	return res, cmdFailed, fmt.Sprintf("engine %s failed (exit code %d)", args[0], res.code)
}

func resetOutputDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil {
		if fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		} else {
			if err := os.Remove(dir); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("output path is not a directory")
	}
	return os.Chmod(dir, 0o700)
}

// csConvertArgs picks the conversion target and mapping argument for convertcs.
// The CLI cannot read a mapping directory for a single-file target, so a single
// mapping is passed as a concrete file and multi-mapping jobs target the input
// directory.
func (s *Server) csConvertArgs(j *job, target, mappingDir string) (convTarget, mappingArg string, passMapping bool) {
	mappings := j.mappingPaths()
	if len(mappings) == 0 {
		return target, "", false
	}
	if len(mappings) == 1 {
		full := filepath.Join(mappingDir, filepath.FromSlash(mappings[0]))
		return target, full, true
	}
	if len(j.sourceRels) == 1 {
		return filepath.Join(j.dir, "input"), mappingDir, true
	}
	return target, mappingDir, true
}

func (s *Server) runAutoOp(ctx context.Context, op *jobOp) {
	j := op.job
	j.markRunning("running")
	s.logger.Info("job started", "job_id", j.id, "target", j.target, "use_llm", op.useLLM, "phase", "running")

	llmActive := op.useLLM && s.cfg.Server.AllowLLM
	outDir := filepath.Join(j.dir, "out")
	mappingDir := filepath.Join(j.dir, "mappings")
	target := j.sourceTarget()
	initialMappings := j.mappingCount()
	if initialMappings > 0 || j.target == "py" {
		j.skipDraftStage(op.useLLM)
	}

	updateAutoLLM := func() {
		total := j.collector.llmCalls()
		j.setLLMState(op.useLLM, total, op.useLLM && total > 0)
	}

	fail := func(stage string, res engineResult, outcome cmdOutcome, errMsg string) {
		if outcome == cmdCancelled {
			if stage == "draft" {
				j.finishDraftStage(stageCancelled, res.calls, false, "cancelled")
			} else {
				j.finishConvertStage(stageCancelled, res.calls, false, "cancelled")
				j.markConvertFailed("cancelled")
			}
			updateAutoLLM()
			s.finalizeCancelled(j, op)
			return
		}
		effective := op.useLLM && res.calls > 0
		if stage == "draft" {
			j.finishDraftStage(stageFailed, res.calls, effective, errMsg)
		} else {
			j.finishConvertStage(stageFailed, res.calls, effective, errMsg)
			j.markConvertFailed(errMsg)
		}
		updateAutoLLM()
		s.finalizeFailed(j, op, errMsg)
	}

	runDiscover := func(args []string) bool {
		j.setPhase("discover")
		j.beginDraftStage(op.useLLM)
		res, outcome, errMsg := s.runEngineCmd(ctx, op, "discover", op.useLLM, false, args)
		if outcome != cmdOK {
			fail("draft", res, outcome, errMsg)
			return false
		}
		updateAutoLLM()
		s.refreshMappings(j)
		effective := op.useLLM && (res.calls > 0 || s.mappingsHaveAIMarker(j))
		j.finishDraftStage(stageDone, res.calls, effective, "")
		return true
	}

	runConvert := func(args []string) bool {
		j.setPhase("convert")
		j.beginConvertStage(op.useLLM)
		if err := resetOutputDir(outDir); err != nil {
			errMsg := "failed to prepare conversion output directory"
			j.finishConvertStage(stageFailed, 0, false, errMsg)
			j.markConvertFailed(errMsg)
			updateAutoLLM()
			s.logger.Error("convert output reset failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
			s.finalizeFailed(j, op, errMsg)
			return false
		}
		res, outcome, errMsg := s.runEngineCmd(ctx, op, "convert", op.useLLM, false, args)
		if outcome != cmdOK {
			fail("convert", res, outcome, errMsg)
			return false
		}
		updateAutoLLM()
		s.refreshMappings(j)
		if !dirHasOutput(outDir) {
			errMsg := "conversion produced no output"
			j.finishConvertStage(stageFailed, res.calls, op.useLLM && res.calls > 0, errMsg)
			j.markConvertFailed(errMsg)
			updateAutoLLM()
			s.finalizeFailed(j, op, errMsg)
			return false
		}
		j.finishConvertStage(stageDone, res.calls, op.useLLM && res.calls > 0, "")
		j.markConvertDone(listConvertedFiles(outDir))
		if op.useLLM && j.collector.llmCalls() == 0 {
			j.addNote("LLM requested but engine made 0 LLM calls")
		}
		s.finalizeDone(j, op)
		return true
	}

	switch j.target {
	case "py":
		args := s.withCommonArgs(j, llmActive, "convertbatchpy", target, "-out", outDir)
		runConvert(args)
		return
	case "cs":
		if initialMappings == 0 {
			args := s.withCommonArgs(j, llmActive, "discover", target, "-target", "cs", "-out", mappingDir)
			if !runDiscover(args) {
				return
			}
		}
		convTarget, mapArg, passMapping := s.csConvertArgs(j, target, mappingDir)
		var args []string
		if passMapping {
			args = s.withCommonArgs(j, llmActive, "convertcs", convTarget, "-mapping", mapArg, "-out", outDir)
		} else {
			args = s.withCommonArgs(j, llmActive, "convertcs", convTarget, "-out", outDir)
		}
		runConvert(args)
		return
	case "go":
		if initialMappings == 0 {
			args := s.withCommonArgs(j, llmActive, "discover", target, "-out", mappingDir)
			if !runDiscover(args) {
				return
			}
			if j.mappingCount() == 0 {
				j.addNote("discovery produced no drafts; using direct fn-lib conversion")
				args = s.withCommonArgs(j, llmActive, "convertgo", target, "-base", outDir)
				if !runConvert(args) {
					return
				}
			} else {
				args = s.withCommonArgs(j, llmActive, "convertgo", target, "-mapping", mappingDir, "-base", outDir)
				if !runConvert(args) {
					return
				}
			}
		} else {
			args := s.withCommonArgs(j, llmActive, "convertgo", target, "-mapping", mappingDir, "-base", outDir)
			runConvert(args)
		}
		return
	default:
		s.finalizeFailed(j, op, "unsupported target")
	}
}

func (s *Server) runDraftOp(ctx context.Context, op *jobOp) {
	j := op.job
	j.markRunning("drafting")
	s.logger.Info("job started", "job_id", j.id, "target", j.target, "use_llm", op.useLLM, "phase", "drafting")

	llmActive := op.useLLM && s.cfg.Server.AllowLLM
	mappingDir := filepath.Join(j.dir, "mappings")
	scenariosDir := filepath.Join(j.dir, "scenarios")
	target := j.sourceTarget()
	initialMappings := j.mappingCount()

	failDraft := func(res engineResult, outcome cmdOutcome, errMsg string) {
		if outcome == cmdCancelled {
			j.finishDraftStage(stageCancelled, res.calls, false, "cancelled")
			j.setLLMState(op.useLLM, res.calls, false)
			s.finalizeCancelled(j, op)
			return
		}
		effective := false
		j.finishDraftStage(stageFailed, res.calls, effective, errMsg)
		j.setLLMState(op.useLLM, res.calls, effective)
		s.logger.Warn("draft failed", "job_id", j.id, "stage", "discover", "error", errMsg, "exit_code", res.code)
		s.finalizeFailed(j, op, errMsg)
	}

	if initialMappings == 0 {
		j.beginDraftStage(op.useLLM)
		var args []string
		if j.target == "cs" {
			args = s.withCommonArgs(j, llmActive, "discover", target, "-target", "cs", "-out", mappingDir)
		} else {
			args = s.withCommonArgs(j, llmActive, "discover", target, "-out", mappingDir)
		}
		res, outcome, errMsg := s.runEngineCmd(ctx, op, "discover", op.useLLM, false, args)
		if outcome != cmdOK {
			failDraft(res, outcome, errMsg)
			return
		}
		s.refreshMappings(j)
		effective := op.useLLM && (res.calls > 0 || s.mappingsHaveAIMarker(j))
		j.finishDraftStage(stageDone, res.calls, effective, "")
		j.setLLMState(op.useLLM, res.calls, effective)
		if op.useLLM && !effective {
			j.addNote("LLM requested but draft used deterministic naming (no AI-suggested names)")
		}
		if j.mappingCount() == 0 {
			if j.target == "go" {
				j.addNote("discovery produced no drafts; conversion will use direct fn-lib mode")
			} else {
				j.addNote("discovery produced no drafts")
			}
		}
		if j.target == "go" {
			artifacts := scanScenarioArtifacts(scenariosDir)
			if len(artifacts) > 0 {
				j.setScenarios(stageDone, artifacts, "", nil, "")
				s.logger.Info("scenarios generated", "job_id", j.id, "status", stageDone, "artifacts", len(artifacts))
			} else {
				notes := []string{"no dispatch-axis scenario artifacts were generated"}
				j.setScenarios(stageSkipped, []scenarioArtifactJSON{}, "", notes, "")
				s.logger.Info("scenarios generated", "job_id", j.id, "status", stageSkipped, "artifacts", 0)
			}
		} else {
			notes := []string{"scenarios are not applicable to target cs"}
			j.setScenarios(stageSkipped, []scenarioArtifactJSON{}, "", notes, "")
		}
	} else {
		j.skipDraftStage(op.useLLM)
		j.setLLMState(op.useLLM, 0, false)
		j.addNote("mappings uploaded; skipped discover")
		if op.useLLM {
			j.addNote("LLM requested but discover was skipped because mappings were uploaded")
		}
		if j.target == "cs" {
			notes := []string{"scenarios are not applicable to target cs"}
			j.setScenarios(stageSkipped, []scenarioArtifactJSON{}, "", notes, "")
		} else {
			j.beginScenariosStage(false)
			flowArgs := s.withBaseArgsForJob(j, "flow", target, "-scenarios", "-scenarios-dir", scenariosDir)
			flowRes, flowOutcome, flowErr := s.runEngineCmd(ctx, op, "scenarios", false, false, flowArgs)
			if flowOutcome == cmdCancelled {
				j.finishScenariosStage(stageCancelled, "cancelled")
				s.finalizeCancelled(j, op)
				return
			}
			flowFailed := flowOutcome != cmdOK

			axesText := ""
			axesNotes := []string{}
			axesArgs := s.withCommonArgs(j, false, "discover", target, "-list-axes")
			axesRes, axesOutcome, axesErr := s.runEngineCmd(ctx, op, "axes", false, true, axesArgs)
			if axesOutcome == cmdCancelled {
				j.finishScenariosStage(stageCancelled, "cancelled")
				s.finalizeCancelled(j, op)
				return
			}
			if axesOutcome == cmdOK {
				axesText = strings.TrimSpace(sanitizeText(axesRes.stdout, j))
				if len(axesText) > maxAxesTextBytes {
					axesText = axesText[:maxAxesTextBytes] + "\n…"
				}
			} else {
				axesNotes = append(axesNotes, "axes preview failed: "+axesErr)
			}

			artifacts := scanScenarioArtifacts(scenariosDir)
			var status, stageErr string
			notes := []string{}
			if flowFailed {
				status = stageFailed
				stageErr = flowErr
				notes = append(notes, "scenario generation failed: "+flowErr)
				j.addNote("scenario generation failed; mapping editing and conversion are unaffected")
				s.logger.Warn("scenario generation failed", "job_id", j.id, "error", flowErr, "exit_code", flowRes.code)
			} else if len(artifacts) > 0 {
				status = stageDone
			} else {
				status = stageSkipped
				notes = append(notes, "no dispatch-axis scenario artifacts were generated")
			}
			notes = append(notes, axesNotes...)
			j.setScenarios(status, artifacts, axesText, notes, stageErr)
			s.logger.Info("scenarios generated", "job_id", j.id, "status", status, "artifacts", len(artifacts))
		}
	}

	s.finalizeDrafted(j, op)
}

func (s *Server) runConvertOp(ctx context.Context, op *jobOp) {
	j := op.job
	j.markRunning("converting")
	s.logger.Info("job started", "job_id", j.id, "target", j.target, "use_llm", op.useLLM, "phase", "converting")

	llmActive := op.useLLM && s.cfg.Server.AllowLLM
	outDir := filepath.Join(j.dir, "out")
	mappingDir := filepath.Join(j.dir, "mappings")
	target := j.sourceTarget()

	j.beginConvertStage(op.useLLM)
	if err := resetOutputDir(outDir); err != nil {
		errMsg := "failed to prepare conversion output directory"
		j.finishConvertStage(stageFailed, 0, false, errMsg)
		j.markConvertFailed(errMsg)
		j.setLLMState(op.useLLM, 0, false)
		s.logger.Error("convert output reset failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
		s.finalizeFailed(j, op, errMsg)
		return
	}
	s.logger.Info("conversion output cleared", "job_id", j.id, "phase", "converting")
	s.refreshMappings(j)

	var args []string
	switch j.target {
	case "go":
		if len(j.mappingPaths()) == 0 {
			j.addNote("conversion running without mappings; using direct fn-lib mode")
			args = s.withCommonArgs(j, llmActive, "convertgo", target, "-base", outDir)
		} else {
			args = s.withCommonArgs(j, llmActive, "convertgo", target, "-mapping", mappingDir, "-base", outDir)
		}
	case "cs":
		convTarget, mapArg, passMapping := s.csConvertArgs(j, target, mappingDir)
		if passMapping {
			args = s.withCommonArgs(j, llmActive, "convertcs", convTarget, "-mapping", mapArg, "-out", outDir)
		} else {
			args = s.withCommonArgs(j, llmActive, "convertcs", convTarget, "-out", outDir)
		}
	default:
		errMsg := "unsupported target"
		j.finishConvertStage(stageFailed, 0, false, errMsg)
		j.markConvertFailed(errMsg)
		s.finalizeFailed(j, op, errMsg)
		return
	}

	res, outcome, errMsg := s.runEngineCmd(ctx, op, "convert", op.useLLM, false, args)
	if outcome == cmdCancelled {
		j.finishConvertStage(stageCancelled, res.calls, false, "cancelled")
		j.setLLMState(op.useLLM, res.calls, false)
		s.finalizeCancelled(j, op)
		return
	}
	effective := op.useLLM && res.calls > 0
	if outcome != cmdOK {
		j.finishConvertStage(stageFailed, res.calls, effective, errMsg)
		j.setLLMState(op.useLLM, res.calls, effective)
		j.markConvertFailed(errMsg)
		s.logger.Warn("conversion failed", "job_id", j.id, "error", errMsg, "exit_code", res.code)
		s.finalizeFailed(j, op, errMsg)
		return
	}
	s.refreshMappings(j)
	if !dirHasOutput(outDir) {
		errMsg := "conversion produced no output"
		j.finishConvertStage(stageFailed, res.calls, effective, errMsg)
		j.setLLMState(op.useLLM, res.calls, effective)
		j.markConvertFailed(errMsg)
		s.finalizeFailed(j, op, errMsg)
		return
	}
	j.finishConvertStage(stageDone, res.calls, effective, "")
	j.setLLMState(op.useLLM, res.calls, effective)
	if op.useLLM && res.calls == 0 {
		j.addNote("LLM requested but engine made 0 LLM calls")
	}
	j.markConvertDone(listConvertedFiles(outDir))
	s.finalizeDone(j, op)
}
