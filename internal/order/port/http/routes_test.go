package http

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/require"

	dbMocks "goshop/pkg/dbs/mocks"
)

func TestRoutes(t *testing.T) {
	mockDB := dbMocks.NewDatabase(t)
	engine := gin.New()
	Routes(engine.Group("/"), mockDB, validation.New())

	var paths []string
	for _, rt := range engine.Routes() {
		paths = append(paths, rt.Method+" "+rt.Path)
	}
	require.Contains(t, paths, "GET /coupons/active")
	require.Contains(t, paths, "GET /coupons/:code")
}
