package quota_test

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/quota"
)

func TestQuotaRepositoryInterface_Compliance(t *testing.T) {
	repo, _, _ := setupTestRepository(t)

	var _ app.QuotaRepository = repo
	var _ quota.Repository = repo
}
