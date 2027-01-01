package compilegate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tux-migration-tool/internal/plan"
)

func writeCGFile(t *testing.T, base, rel, content string) {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func cgMapping() *plan.Mapping {
	return &plan.Mapping{Service: "svc", Module: "app/svc", ReadDBs: []string{"PRIMARY"}}
}

func cgFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	writeCGFile(t, base, "svc/models/svc.go", `package models

type Request struct{ Name string }
type Response struct{ Name string }
`)
	writeCGFile(t, base, "svc/db/interface.go", `package db

import (
	"context"

	"app/pkg/logger"
	"app/svc/models"

	"github.com/jmoiron/sqlx"
	"gorm.io/gorm"
)

var _ *gorm.DB

type SvcStore interface {
	GetDB() *sqlx.DB
	GetOne(ctx context.Context, id string) (*models.Response, error)
}

type store struct {
	db *sqlx.DB
}

func NewSvcStore(db *sqlx.DB) SvcStore { return &store{db: db} }

func (s *store) GetDB() *sqlx.DB { return s.db }

func (s *store) GetOne(ctx context.Context, id string) (*models.Response, error) {
	logger.Log(ctx).Debug("one")
	return &models.Response{Name: id}, nil
}
`)
	writeCGFile(t, base, "svc/controller/interface.go", `package controller

import (
	"app/svc/db"
	"app/svc/models"
)

type svcController struct {
	store db.SvcStore
}

type SvcController interface {
	Do(request *models.Request) (*models.Response, error)
}

func NewSvcController(store db.SvcStore) SvcController {
	return &svcController{store: store}
}
`)
	writeCGFile(t, base, "svc/controller/svc.go", `package controller

import (
	"app/pkg/logger"
	"app/svc/models"
)

func (c *svcController) Do(request *models.Request) (*models.Response, error) {
	logger.Log(nil).Debug("start")
	return c.store.GetOne(nil, request.Name)
}
`)
	return base
}

func TestCheckEmptyAndStubOnlyTreesFailSetup(t *testing.T) {
	empty := t.TempDir()
	res, err := Check(context.Background(), Options{BaseDir: empty, Mapping: cgMapping()})
	if err == nil {
		t.Fatalf("empty tree must fail setup, got result %+v", res)
	}
	if res.OK {
		t.Fatalf("empty tree must not be OK: %+v", res)
	}
	// A tree carrying only a pkg/ support file still has zero generated
	// packages and must fail setup, not build green off the gate's stubs.
	stubOnly := t.TempDir()
	writeCGFile(t, stubOnly, "pkg/logger/logger.go", "package logger\n")
	writeCGFile(t, stubOnly, "README.txt", "no generated packages here\n")
	res, err = Check(context.Background(), Options{BaseDir: stubOnly, Mapping: cgMapping()})
	if err == nil {
		t.Fatalf("stub-only tree must fail setup, got result %+v", res)
	}
	if res.OK {
		t.Fatalf("stub-only tree must not be OK: %+v", res)
	}
}

func TestCheckMissingToolchainDegrades(t *testing.T) {
	base := cgFixture(t)
	t.Setenv("PATH", "")
	res, err := Check(context.Background(), Options{BaseDir: base, Mapping: cgMapping()})
	if err != nil {
		t.Fatalf("missing toolchain should degrade, not error: %v", err)
	}
	if !res.Degraded || res.DegradeReason == "" {
		t.Fatalf("expected degraded result, got %+v", res)
	}
	bodyRes, berr := CheckBody(context.Background(), Options{BaseDir: base, Mapping: cgMapping()}, "controller", "cand.go", "Do", "package controller\nfunc (c *svcController) Do(request *models.Request) (*models.Response, error) { return nil, nil }\n")
	if berr != nil {
		t.Fatalf("CheckBody missing toolchain should degrade, not error: %v", berr)
	}
	if !bodyRes.Degraded {
		t.Fatalf("expected degraded CheckBody result, got %+v", bodyRes)
	}
}

func TestCheckGeneratedTreeCompilesWithStubDeps(t *testing.T) {
	base := cgFixture(t)
	res, err := Check(context.Background(), Options{BaseDir: base, Mapping: cgMapping()})
	if err != nil {
		t.Fatalf("Check setup error: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected green compile gate, errors=%v\noutput:\n%s", res.Errors, res.Output)
	}
}

func TestCheckDetectsBrokenTypes(t *testing.T) {
	base := cgFixture(t)
	writeCGFile(t, base, "svc/controller/broken.go", `package controller

import "app/svc/models"

var _ string = 1

func (c *svcController) Broken(request *models.Request) {}
`)
	res, err := Check(context.Background(), Options{BaseDir: base, Mapping: cgMapping()})
	if err != nil {
		t.Fatalf("broken types should be a compile failure, not setup error: %v", err)
	}
	if res.OK {
		t.Fatalf("expected compile failure, got OK")
	}
	if len(res.Errors) == 0 {
		t.Fatalf("expected trimmed compiler errors")
	}
}

func TestCheckPackagesOptionNarrowsBuild(t *testing.T) {
	base := cgFixture(t)
	writeCGFile(t, base, "svc/extra/broken.go", `package extra

var _ string = 1
`)
	allRes, err := Check(context.Background(), Options{BaseDir: base, Mapping: cgMapping()})
	if err != nil {
		t.Fatalf("setup error: %v", err)
	}
	if allRes.OK {
		t.Fatalf("unrelated broken package should fail the full build")
	}
	narrow, err := Check(context.Background(), Options{BaseDir: base, Mapping: cgMapping(), Packages: []string{"svc/controller"}})
	if err != nil {
		t.Fatalf("narrowed setup error: %v", err)
	}
	if !narrow.OK {
		t.Fatalf("narrowed build should ignore svc/extra, errors=%v", narrow.Errors)
	}
	missing, err := Check(context.Background(), Options{BaseDir: base, Mapping: cgMapping(), Packages: []string{"svc/nope"}})
	if err == nil {
		t.Fatalf("unknown package selection should fail setup, got %+v", missing)
	}
}
