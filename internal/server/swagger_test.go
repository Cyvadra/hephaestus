package server

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/swaggo/swag"

	_ "github.com/Cyvadra/hephaestus/docs/swagger"
)

// TestSwaggerCoversAPIRoutes fails when a route under /api/v1 has no Swagger
// annotation, which the generated-file freshness check cannot notice.
func TestSwaggerCoversAPIRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	doc, err := swag.ReadDoc()
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal([]byte(doc), &spec); err != nil {
		t.Fatal(err)
	}
	param := regexp.MustCompile(`:(\w+)`)
	srv := New(newAuthService(t), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	for _, route := range srv.engine.Routes() {
		path, ok := strings.CutPrefix(route.Path, "/api/v1")
		if !ok {
			continue
		}
		path = param.ReplaceAllString(path, "{$1}")
		if _, ok := spec.Paths[path][strings.ToLower(route.Method)]; !ok {
			t.Errorf("%s %s has no Swagger annotation", route.Method, path)
		}
	}
}
