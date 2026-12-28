package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Cyvadra/hephaestus/internal/store"
	"github.com/Cyvadra/hephaestus/internal/tooltask"
	"github.com/gin-gonic/gin"
)

type fakeToolTasks struct{}

func (fakeToolTasks) List(uint) ([]store.ToolTask, error) {
	return []store.ToolTask{{ID: 3, Tool: "shell", Status: store.ToolTaskRunning, StartedAt: time.Now()}}, nil
}
func (fakeToolTasks) Stop(_, taskID uint) error {
	switch taskID {
	case 3:
		return nil
	case 4:
		return tooltask.ErrFinished
	}
	return tooltask.ErrNotFound
}

func TestToolTaskRoutes(t *testing.T) {
	s := &Server{toolTasks: fakeToolTasks{}}
	engine := gin.New()
	engine.GET("/sessions/:id/tool-tasks", s.listToolTasks)
	engine.POST("/sessions/:id/tool-tasks/:taskID/cancel", s.cancelToolTask)
	for _, test := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/sessions/7/tool-tasks", `"id":3`, http.StatusOK},
		{"POST", "/sessions/7/tool-tasks/3/cancel", "cancelling", http.StatusAccepted},
		{"POST", "/sessions/7/tool-tasks/4/cancel", "finished", http.StatusConflict},
		{"POST", "/sessions/7/tool-tasks/5/cancel", "not found", http.StatusNotFound},
		{"POST", "/sessions/7/tool-tasks/x/cancel", "", http.StatusBadRequest},
	} {
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(test.method, test.path, nil))
		if recorder.Code != test.status || !strings.Contains(recorder.Body.String(), test.body) {
			t.Errorf("%s %s = %d %s", test.method, test.path, recorder.Code, recorder.Body)
		}
	}
}
