package validate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/plan"
)

func testMapping() *plan.Mapping {
	return &plan.Mapping{Service: "svc", Module: "app/svc", ReadDBs: []string{"PRIMARY"}}
}

func writeFile(t *testing.T, base, rel, content string) {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func stagedTree(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	writeFile(t, base, "svc/models/svc.go", `package models

type Request struct {
	Name string `+"`json:\"name\"`"+`
}

type Response struct {
	Name string `+"`json:\"name\"`"+`
}
`)
	writeFile(t, base, "svc/db/interface.go", `package db

import (
	"context"

	"app/pkg/logger"
	"app/svc/models"

	"github.com/jmoiron/sqlx"
)

type SvcStore interface {
	GetDB() *sqlx.DB
	GetOne(ctx context.Context, id string) (*models.Response, error)
}

type store struct {
	db *sqlx.DB
}

func NewSvcStore(db *sqlx.DB) SvcStore {
	return &store{db: db}
}

func (s *store) GetDB() *sqlx.DB { return s.db }

func (s *store) GetOne(ctx context.Context, id string) (*models.Response, error) {
	logger.Log(ctx).Debug("one")
	return &models.Response{Name: id}, nil
}
`)
	writeFile(t, base, "svc/controller/interface.go", `package controller

import (
	"context"

	"app/svc/db"
	"app/svc/models"
)

type svcController struct {
	store db.SvcStore
}

type SvcController interface {
	Do(ctx context.Context, request *models.Request) (data []*models.Response, err error)
}

func NewSvcController(store db.SvcStore) SvcController {
	return &svcController{store: store}
}
`)
	writeFile(t, base, "svc/controller/svc.go", `package controller

import (
	"context"

	"app/pkg/logger"
	"app/svc/models"
)

func (c *svcController) Do(ctx context.Context, request *models.Request) (data []*models.Response, err error) {
	logger.Log(ctx).Debug("START")
	defer logger.Log(ctx).Debug("END")
	row, err := c.store.GetOne(ctx, request.Name)
	if err != nil {
		return nil, err
	}
	data = append(data, row)
	return data, nil
}
`)
	writeFile(t, base, "svc/handler/interface.go", `package handler

import (
	"app/pkg/repo"
	"app/svc/controller"
	"app/svc/db"

	"github.com/gin-gonic/gin"
)

type svcHandler struct {
	controller controller.SvcController
}

type SvcHandler interface {
	Do(ctx *gin.Context)
}

func NewSvcHandler(controller controller.SvcController) SvcHandler {
	return &svcHandler{controller: controller}
}

func SvcController(repo repo.DataObject) controller.SvcController {
	store := db.NewSvcStore(repo.Databases.ReadDatabase.PRIMARY)
	return controller.NewSvcController(store)
}
`)
	writeFile(t, base, "svc/handler/svc.go", `package handler

import (
	"app/pkg/logger"
	"app/pkg/network"
	"app/svc/models"

	"github.com/gin-gonic/gin"
)

func (h *svcHandler) Do(ctx *gin.Context) {
	logger.Log(ctx).Debug("SERVICE-START")
	var request models.Request
	gCtx := &network.GinContext{Context: ctx}
	if err := ctx.BindJSON(&request); err != nil {
		gCtx.BadRequestJSON(err, request)
		return
	}
	data, err := h.controller.Do(ctx, &request)
	if err != nil {
		gCtx.FailureJSON(err)
		return
	}
	if data == nil {
		gCtx.NoContentJSON()
		return
	}
	gCtx.SuccessJSON(data)
}
`)
	return base
}

func TestCompileGeneratedPasses(t *testing.T) {
	base := stagedTree(t)
	res := CompileGenerated(context.Background(), base, testMapping())
	if !res.OK || !res.CompileOK {
		t.Fatalf("expected green generated compile gate, got OK=%v CompileOK=%v errs=%v summary=%q", res.OK, res.CompileOK, res.Errors, res.Summary)
	}
	if res.Tier != "compile" || res.DegradeReason != "" {
		t.Fatalf("unexpected tier/degrade: %+v", res)
	}
}

func TestCompileGeneratedDetectsBrokenTrees(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, base string)
	}{
		{
			name: "missing interface method",
			mutate: func(t *testing.T, base string) {
				writeFile(t, base, "svc/controller/svc.go", "package controller\n")
			},
		},
		{
			name: "unused import",
			mutate: func(t *testing.T, base string) {
				writeFile(t, base, "svc/controller/unused.go", "package controller\n\nimport \"fmt\"\n\nvar _ = 1\n")
			},
		},
		{
			name: "slice scalar field error",
			mutate: func(t *testing.T, base string) {
				writeFile(t, base, "svc/controller/svc.go", `package controller

import (
	"context"

	"app/svc/models"
)

func (c *svcController) Do(ctx context.Context, request *models.Request) (data []*models.Response, err error) {
	var s string = 1
	_ = s
	return data, nil
}
`)
			},
		},
		{
			name: "wrong helper type",
			mutate: func(t *testing.T, base string) {
				writeFile(t, base, "svc/controller/fns.go", `package controller

import "context"

func (c *svcController) Helper(ctx context.Context, n int) int { return n }
`)
				writeFile(t, base, "svc/controller/svc.go", `package controller

import (
	"context"

	"app/svc/models"
)

func (c *svcController) Do(ctx context.Context, request *models.Request) (data []*models.Response, err error) {
	_ = c.Helper(ctx, "not-an-int")
	return data, nil
}
`)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := stagedTree(t)
			tc.mutate(t, base)
			res := CompileGenerated(context.Background(), base, testMapping())
			if res.OK || res.CompileOK {
				t.Fatalf("expected compile failure for %s, got OK=true output summary=%q", tc.name, res.Summary)
			}
			if len(res.Errors) == 0 {
				t.Fatalf("expected trimmed errors for %s", tc.name)
			}
		})
	}
}

func TestValidatorAutoRunsGeneratedGateWithoutMainGo(t *testing.T) {
	base := stagedTree(t)
	v := New(Options{Compile: "auto"}).WithGeneratedTarget(base, testMapping(), false)
	res := v.CompileAll(context.Background())
	if !res.OK || !res.CompileOK {
		t.Fatalf("auto generated gate should pass with empty mainGo: %+v", res)
	}
	if res.DegradeReason != "" {
		t.Fatalf("expected no degrade, got %q", res.DegradeReason)
	}
	// Break the tree and verify auto now fails (not degrades).
	writeFile(t, base, "svc/controller/svc.go", "package controller\n")
	res = v.CompileAll(context.Background())
	if res.OK || res.CompileOK {
		t.Fatalf("auto generated gate should detect broken tree: %+v", res)
	}
	if res.DegradeReason != "" {
		t.Fatalf("compile failure should not be reported as degrade: %q", res.DegradeReason)
	}
}

func TestValidatorNeverSkipsGeneratedGate(t *testing.T) {
	base := stagedTree(t)
	writeFile(t, base, "svc/controller/svc.go", "package controller\n")
	v := New(Options{Compile: "never"}).WithGeneratedTarget(base, testMapping(), false)
	res := v.CompileAll(context.Background())
	if !res.OK || len(res.Errors) != 0 {
		t.Fatalf("never should skip compile gate: %+v", res)
	}
	if !strings.Contains(res.DegradeReason, "never") {
		t.Fatalf("expected never degrade reason, got %q", res.DegradeReason)
	}
}

func TestValidatorAlwaysErrorsWhenToolchainUnavailable(t *testing.T) {
	base := stagedTree(t)
	t.Setenv("PATH", "")
	v := New(Options{Compile: "always"}).WithGeneratedTarget(base, testMapping(), false)
	res := v.CompileAll(context.Background())
	if res.OK {
		t.Fatalf("always + unavailable toolchain must be an error state: %+v", res)
	}
	if res.DegradeReason == "" {
		t.Fatalf("expected degrade reason for unavailable toolchain")
	}
}

func TestCompileGeneratedEmptyTreeFails(t *testing.T) {
	base := t.TempDir()
	res := CompileGenerated(context.Background(), base, testMapping())
	if res.OK || res.CompileOK {
		t.Fatalf("empty tree must not pass the generated compile gate: %+v", res)
	}
	if len(res.Errors) == 0 {
		t.Fatalf("expected setup error for empty generated tree")
	}
}

func TestValidatorAlwaysRunsGeneratedTreeOffline(t *testing.T) {
	base := stagedTree(t)
	v := New(Options{Compile: "always"}).WithGeneratedTarget(base, testMapping(), false)
	res := v.CompileAll(context.Background())
	if !res.OK || !res.CompileOK || res.DegradeReason != "" {
		t.Fatalf("offline always with generated tree should run the gate green: %+v", res)
	}
	// Break the tree: always must fail, not degrade.
	writeFile(t, base, "svc/controller/svc.go", "package controller\n")
	res = v.CompileAll(context.Background())
	if res.OK || res.CompileOK {
		t.Fatalf("always broken generated tree must fail: %+v", res)
	}
}

func TestValidatorTargetModuleStillValidatesStagedBaseDirOutsideRoot(t *testing.T) {
	target := t.TempDir()
	writeFile(t, target, "go.mod", "module target\n\ngo 1.21\n")
	writeFile(t, target, "main.go", "package main\n\nfunc main() {}\n")
	base := stagedTree(t)
	v := New(Options{MainGo: filepath.Join(target, "main.go"), Compile: "auto"}).WithGeneratedTarget(base, testMapping(), false)
	res := v.CompileAll(context.Background())
	if !res.OK || !res.CompileOK {
		t.Fatalf("target + healthy staged tree should pass: %+v", res)
	}
	// Break the staged tree outside the target module: the target build is
	// still green, but the staged BaseDir must be validated too.
	writeFile(t, base, "svc/controller/svc.go", "package controller\n")
	res = v.CompileAll(context.Background())
	if res.OK {
		t.Fatalf("broken staged tree outside target module must fail validation: %+v", res)
	}
	if len(res.Errors) == 0 {
		t.Fatalf("expected staged compile errors: %+v", res)
	}
}

func TestCompileGeneratedWithGomockMock(t *testing.T) {
	base := stagedTree(t)
	// add imports context/models that the mock snippet references
	writeFile(t, base, "svc/db/mock_store.go", `package db

import (
	"context"
	reflect "reflect"

	"app/svc/models"

	gomock "go.uber.org/mock/gomock"
)

type MockSvcStore struct {
	ctrl     *gomock.Controller
	recorder *MockSvcStoreMockRecorder
}

type MockSvcStoreMockRecorder struct {
	mock *MockSvcStore
}

func NewMockSvcStore(ctrl *gomock.Controller) *MockSvcStore {
	mock := &MockSvcStore{ctrl: ctrl}
	mock.recorder = &MockSvcStoreMockRecorder{mock}
	return mock
}

func (m *MockSvcStore) EXPECT() *MockSvcStoreMockRecorder { return m.recorder }

func (m *MockSvcStore) GetOne(arg0 context.Context, arg1 string) (*models.Response, error) {
	m.ctrl.T.Helper()
	ret := m.ctrl.Call(m, "GetOne", arg0, arg1)
	ret0, _ := ret[0].(*models.Response)
	ret1, _ := ret[1].(error)
	return ret0, ret1
}

func (mr *MockSvcStoreMockRecorder) GetOne(arg0, arg1 any) *gomock.Call {
	mr.mock.ctrl.T.Helper()
	return mr.mock.ctrl.RecordCallWithMethodType(mr.mock, "GetOne", reflect.TypeOf((*MockSvcStore)(nil).GetOne), arg0, arg1)
}
`)
	res := CompileGenerated(context.Background(), base, testMapping())
	if !res.OK || !res.CompileOK {
		t.Fatalf("mock compile failed: %v", res.Errors)
	}
}
