package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Cyvadra/hephaestus/internal/registry"
)

const defaultConciergeName = "default"

// Open connects to the configured PostgreSQL or SQLite database and migrates
// runtime and persisted configuration models.
func Open(databaseURL string) (*gorm.DB, error) {
	dialector, err := openDialector(databaseURL)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, fmt.Errorf("store: connect database: %w", err)
	}

	if err := db.AutoMigrate(
		&Project{}, &ChatMessage{}, &MessageAttachment{}, &Compression{}, &SessionGoal{}, &PluginState{}, &ChannelBinding{}, &ToolAudit{}, &ChatRun{}, &SteeringReceipt{}, &ChatRunEvent{}, &SubagentRun{}, &SubagentEvent{}, &ToolEvent{}, &ToolTask{},
		&WorkflowRun{}, &WorkflowStepRun{}, &JobRun{}, &JobState{},
		&APIInstance{}, &Lease{},
		&registry.Identity{}, &registry.Impression{}, &registry.ToolGroup{},
		&registry.Concierge{}, &registry.Workflow{}, &registry.Job{},
		&registry.Constant{},
		&registry.TemplateState{},
	); err != nil {
		return nil, fmt.Errorf("store: automigrate: %w", err)
	}
	if err := recreateActiveChatRunIndex(db); err != nil {
		return nil, err
	}
	// Subagents never delegate, so runs no longer record a nesting depth.
	// The legacy column is NOT NULL without a default and would reject inserts.
	if db.Migrator().HasColumn(&SubagentRun{}, "depth") {
		if err := db.Migrator().DropColumn(&SubagentRun{}, "depth"); err != nil {
			return nil, fmt.Errorf("store: drop subagent_runs.depth: %w", err)
		}
	}
	for _, model := range []any{
		&registry.Identity{}, &registry.Impression{}, &registry.ToolGroup{},
		&registry.Concierge{}, &registry.Workflow{}, &registry.Job{},
		&registry.Constant{},
	} {
		if err := db.Model(model).
			Where("created_at IS NULL OR updated_at IS NULL").
			Updates(map[string]any{
				"created_at": gorm.Expr("COALESCE(created_at, CURRENT_TIMESTAMP)"),
				"updated_at": gorm.Expr("COALESCE(updated_at, CURRENT_TIMESTAMP)"),
			}).Error; err != nil {
			return nil, fmt.Errorf("store: backfill registry timestamps: %w", err)
		}
	}
	if err := db.Model(&registry.Concierge{}).
		Where("nickname IS NULL OR nickname = ?", "").
		Update("nickname", gorm.Expr("name")).Error; err != nil {
		return nil, fmt.Errorf("store: backfill concierge nicknames: %w", err)
	}
	if err := db.Model(&registry.Concierge{}).
		Where("default_tool_groups IS NULL").
		Update("default_tool_groups", gorm.Expr("tool_groups")).Error; err != nil {
		return nil, fmt.Errorf("store: backfill concierge default tool groups: %w", err)
	}
	if err := db.Model(&registry.Concierge{}).
		Where("default_plugins IS NULL").
		Update("default_plugins", gorm.Expr("plugins")).Error; err != nil {
		return nil, fmt.Errorf("store: backfill concierge default plugins: %w", err)
	}
	defaultProject, err := ensureDefaultProject(db)
	if err != nil {
		return nil, err
	}
	if err := migrateSessions(db, defaultProject.ID); err != nil {
		return nil, err
	}
	// After migrateSessions: the sessions table is created there rather than
	// by the AutoMigrate call above, so indexing it any earlier fails on a
	// database that does not already have one.
	if err := ensureSearchIndexes(db); err != nil {
		return nil, err
	}

	return db, nil
}

func recreateActiveChatRunIndex(db *gorm.DB) error {
	const index = "idx_chat_runs_active_session"
	if err := db.Exec("DROP INDEX IF EXISTS " + index).Error; err != nil {
		return fmt.Errorf("store: drop active chat-run index: %w", err)
	}
	if err := db.Migrator().CreateIndex(&ChatRun{}, index); err != nil {
		return fmt.Errorf("store: create active chat-run index: %w", err)
	}
	return nil
}

// ensureSearchIndexes enables trigram similarity search and creates GIN
// indexes backing ILIKE-based chat history search (session title/summary and
// message content). Trigram matching is chosen over tsvector/ts_rank because
// it stays consistent with the substring semantics of the existing
// chat_history_search tool and, unlike Postgres's default text-search
// configs, works uniformly for non-whitespace-delimited languages such as
// Chinese. It is a no-op on SQLite, which has no GIN/trigram support and is
// only used for local/dev/test databases.
func ensureSearchIndexes(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	if err := db.Exec(`CREATE EXTENSION IF NOT EXISTS pg_trgm`).Error; err != nil {
		return fmt.Errorf("store: enable pg_trgm: %w", err)
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_sessions_title_trgm ON sessions USING gin (title gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_summary_trgm ON sessions USING gin (summary gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_chat_messages_content_trgm ON chat_messages USING gin (content gin_trgm_ops)`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("store: create search index: %w", err)
		}
	}
	return nil
}

// Close releases the underlying SQL connection pool after all services that
// use the database have stopped.
func Close(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("store: access database pool: %w", err)
	}
	if err := sqlDB.Close(); err != nil {
		return fmt.Errorf("store: close database pool: %w", err)
	}
	return nil
}

func openDialector(databaseURL string) (gorm.Dialector, error) {
	if sqlitePath, ok := strings.CutPrefix(databaseURL, "sqlite://"); ok {
		if sqlitePath == "" {
			return nil, fmt.Errorf("store: SQLite database path is required")
		}
		if sqlitePath != ":memory:" {
			if err := os.MkdirAll(filepath.Dir(sqlitePath), 0o755); err != nil {
				return nil, fmt.Errorf("store: create SQLite database directory: %w", err)
			}
		}
		// Without a busy timeout, concurrent writers (chat runs, jobs, tool
		// events) fail immediately with SQLITE_BUSY; WAL lets readers proceed
		// alongside a writer.
		sep := "?"
		if strings.Contains(sqlitePath, "?") {
			sep = "&"
		}
		pragmas := "_pragma=busy_timeout(10000)"
		if sqlitePath != ":memory:" {
			pragmas += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
		}
		return sqlite.Open(sqlitePath + sep + pragmas), nil
	}
	if databaseURL == "" {
		return nil, fmt.Errorf("store: database URL is required")
	}
	return postgres.Open(withDescribeQueryMode(databaseURL)), nil
}

// withDescribeQueryMode makes pgx send each query unprepared unless the DSN already
// chooses a mode. pgx otherwise caches prepared statements per connection, and
// during a blue/green deploy the new slot's AutoMigrate can add a column while
// the draining slot still holds plans for GORM's SELECT * queries: Postgres
// then rejects them with "cached plan must not change result type" (0A000).
func withDescribeQueryMode(dsn string) string {
	const param = "default_query_exec_mode"
	if strings.Contains(dsn, param+"=") {
		return dsn
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + param + "=cache_describe"
	}
	return strings.TrimSpace(dsn) + " " + param + "=cache_describe"
}

func ensureDefaultProject(db *gorm.DB) (*Project, error) {
	var project Project
	err := db.Where("name = ?", DefaultProjectName).First(&project).Error
	if err == nil {
		return &project, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("store: load default project: %w", err)
	}
	project = Project{
		Name:                   DefaultProjectName,
		Description:            "System default workspace for agent file operations.",
		AvailableConciergeList: []string{defaultConciergeName},
	}
	if err := db.Create(&project).Error; err != nil {
		return nil, fmt.Errorf("store: create default project: %w", err)
	}
	return &project, nil
}

// legacySessionProjectID maps to sessions while allowing the new column to
// remain nullable until existing rows have been assigned a Project.
type legacySessionProjectID struct {
	ProjectID *uint `gorm:"column:project_id"`
}

func (legacySessionProjectID) TableName() string { return "sessions" }

// legacySessionLastMessageTime adds the activity column as nullable so
// existing rows can be backfilled before Session's non-null constraint is
// applied.
type legacySessionLastMessageTime struct {
	LastMessageTime *time.Time `gorm:"column:last_message_time"`
}

func (legacySessionLastMessageTime) TableName() string { return "sessions" }

type legacySession struct {
	ID        uint
	ProjectID *uint
	Settings  datatypes.JSONType[SessionSettings] `gorm:"type:jsonb"`
}

func (legacySession) TableName() string { return "sessions" }

func migrateSessions(db *gorm.DB, defaultProjectID uint) error {
	if !db.Migrator().HasTable(&Session{}) {
		if err := db.AutoMigrate(&Session{}); err != nil {
			return fmt.Errorf("store: create sessions table: %w", err)
		}
		return nil
	}
	if !db.Migrator().HasColumn(&Session{}, "ProjectID") {
		if err := db.Migrator().AddColumn(&legacySessionProjectID{}, "ProjectID"); err != nil {
			return fmt.Errorf("store: add nullable sessions.project_id: %w", err)
		}
	}
	if !db.Migrator().HasColumn(&Session{}, "LastMessageTime") {
		if err := db.Migrator().AddColumn(&legacySessionLastMessageTime{}, "LastMessageTime"); err != nil {
			return fmt.Errorf("store: add nullable sessions.last_message_time: %w", err)
		}
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		var sessions []legacySession
		if err := tx.Where("project_id IS NULL").Find(&sessions).Error; err != nil {
			return fmt.Errorf("list legacy sessions: %w", err)
		}
		for _, sess := range sessions {
			projectID := defaultProjectID
			legacyProject := sess.Settings.Data().Project
			if legacyProject != "" {
				var project Project
				if err := tx.Where("name = ?", legacyProject).First(&project).Error; err == nil {
					projectID = project.ID
				} else if !errors.Is(err, gorm.ErrRecordNotFound) {
					return fmt.Errorf("load legacy project %q: %w", legacyProject, err)
				}
			}
			if err := tx.Model(&legacySession{}).Where("id = ?", sess.ID).Update("project_id", projectID).Error; err != nil {
				return fmt.Errorf("bind project for session %d: %w", sess.ID, err)
			}
		}
		if err := tx.Exec(`
			UPDATE sessions
			SET last_message_time = COALESCE(
				(SELECT timestamp FROM chat_messages WHERE id = sessions.active_leaf_message_id),
				created_at,
				CURRENT_TIMESTAMP
			)
			WHERE last_message_time IS NULL
		`).Error; err != nil {
			return fmt.Errorf("backfill session last message times: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := db.AutoMigrate(&Session{}); err != nil {
		return fmt.Errorf("store: finalize sessions migration: %w", err)
	}
	return nil
}
