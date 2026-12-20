package store

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// The models: one plain struct for each table, with its columns.

type Project struct {
	ID            int64
	Name          string
	CreatedAt     time.Time `gorm:"autoCreateTime:false"`
	Kind          string    `gorm:"default:toy"`
	Repo          string
	Trunk         string   `gorm:"default:main"`
	BudgetUSD     *float64 `gorm:"column:budget_usd"`
	RecipeID      *int64
	RecipeBase    string
	RecipeVersion int
	Trusted       string
	Seen          string
}

type Run struct {
	ID          int64
	ProjectID   int64
	Status      string
	CreatedAt   time.Time `gorm:"autoCreateTime:false"`
	FinishedAt  *time.Time
	MaxAttempts *int
}

type Piece struct {
	ID            int64
	RunID         int64
	Kind          string `gorm:"default:goal"`
	State         string
	LeftState     string
	Guidance      string
	Failed        Map[int]
	Lost          int
	PlanID        *int64
	PlanOK        bool `gorm:"column:plan_ok"`
	TestsAttempt  *int64
	TestsOK       bool `gorm:"column:tests_ok"`
	WrongAttempt  *int64
	ResultID      *int64
	AuditAttempt  *int64
	AuditOK       bool      `gorm:"column:audit_ok"`
	JudgesOK      List[int] `gorm:"column:judges_ok"`
	DescriptionID *int64
	Replied       bool
	Signed        bool
	PinnedSpec    *int64
	ChangesID     *int64
	Base          string
	Stub          string
	Unread        int
	Alone         bool
	ParentID      *int64
	Position      *int
	Depth         int
	CheckOnly     bool
	CreatedAt     time.Time `gorm:"autoCreateTime:false"`
}

type Spec struct {
	ID          int64
	PieceID     int64
	Version     int
	Title       string
	OutOfScope  string
	Assumptions List[string]
	Author      string     `gorm:"default:user"`
	CreatedAt   *time.Time `gorm:"autoCreateTime:false"`
	SignedAt    *time.Time
	FromSpec    *int64
}

type Requirement struct {
	SpecID int64
	Number int
	Text   string
	Judged bool
}

type Worker struct {
	ID          int64
	Name        string
	TokenHash   []byte
	Session     string
	Revoked     bool
	Free        int
	LastSeen    *time.Time
	Paused      string
	PausedUntil *time.Time
	Usage       Map[float64]
	CreatedAt   time.Time `gorm:"autoCreateTime:false"`
}

type WorkerModel struct {
	WorkerID int64
	Position int
	Name     string
	Family   string
	Strength string
}

type WorkerCan struct {
	WorkerID int64
	Kind     string
	Duty     string
}

type Job struct {
	ID        int64
	PieceID   int64
	Duty      string
	Slot      int
	Status    string    `gorm:"default:ready"`
	CreatedAt time.Time `gorm:"autoCreateTime:false"`
	ReadyAt   time.Time
	Avoid     string
}

type Attempt struct {
	ID           int64
	JobID        int64
	PieceID      int64
	Duty         string
	WorkerID     int64
	Model        string
	Family       string
	Strength     string
	Independence int
	TokenHash    []byte
	StartedAt    time.Time
	Deadline     time.Time
	Listed       bool
	BlindLocked  bool
	Seen         int64
	Base         string
	Doing        string
	CostUSD      float64 `gorm:"column:cost_usd"`
	InputTokens  int64
	CachedTokens int64
	OutputTokens int64
	Turns        int
	EndedAt      *time.Time
	Outcome      *string
	Reason       string
}

type Plan struct {
	ID          int64
	PieceID     int64
	AttemptID   int64
	Interface   string
	Approach    string
	Constraints string
	Patch       string
	Split       json.RawMessage `gorm:"serializer:json"` // null for an ordinary plan
}

type Result struct {
	ID        int64
	PieceID   int64
	AttemptID int64
	Solution  json.RawMessage `gorm:"serializer:json"`
	Failing   string
	CreatedAt time.Time `gorm:"autoCreateTime:false"`
}

type Test struct {
	ID            int64
	PieceID       int64
	AttemptID     int64
	Kind          string
	Requirement   int
	Body          json.RawMessage `gorm:"serializer:json"`
	ResultID      *int64
	Valid         *bool
	Fair          *bool
	Unfair        string
	CheckedBy     *int64
	FailedTimes   int
	Questioned    bool
	Ruled         bool
	AlreadyPasses bool
}

type WrongAnswer struct {
	ID          int64
	PieceID     int64
	AttemptID   int64
	Requirement int
	Solution    json.RawMessage `gorm:"serializer:json"`
}

type Description struct {
	ID        int64
	PieceID   int64
	ResultID  int64
	AttemptID int64
	Summary   string
	Body      string
	Facts     json.RawMessage `gorm:"serializer:json"`
}

type TestRun struct {
	ID           int64
	PieceID      int64
	Purpose      string
	ResultID     int64
	AttemptID    *int64
	TestsAttempt *int64
	Status       string `gorm:"default:queued"`
	Lease        int
	LeaseUntil   *time.Time
	CreatedAt    time.Time `gorm:"autoCreateTime:false"`
	EndedAt      *time.Time
}

type TestResult struct {
	RunID   int64
	TestID  int64
	Passed  bool
	Failure string
	Got     string
}

type Verdict struct {
	ID            int64
	PieceID       int64
	AttemptID     int64
	Duty          string
	Slot          int
	Passed        bool
	PlanID        *int64
	ResultID      *int64
	DescriptionID *int64
	Evidence      json.RawMessage `gorm:"serializer:json"`
	Closes        json.RawMessage `gorm:"serializer:json"`
	Reason        string
	Independence  int
}

type Objection struct {
	ID       int64
	PieceID  int64
	RaisedBy int64
	Body     string
	ClosedBy *int64
	Evidence string
}

type Transition struct {
	ID        int64
	PieceID   int64
	At        time.Time
	Event     string
	FromState string
	ToState   string
	Charged   string
	AttemptID *int64
	Reason    string
	Detail    string
}

type ToolCall struct {
	AttemptID int64
	CallID    string
	Tool      string
	Answer    json.RawMessage `gorm:"serializer:json"`
	At        time.Time
}

type Ruling struct {
	AttemptID int64
	TestID    int64
	Fault     string
	Quote     string
	Reason    string
}

type Conversation struct {
	PieceID         int64 `gorm:"primaryKey;autoIncrement:false"`
	ProjectID       int64
	TargetRun       *int64
	AcceptedClashes List[string]
	CreatedAt       time.Time `gorm:"autoCreateTime:false"`
	Closed          bool
}

type Message struct {
	ID      int64
	PieceID int64
	Author  string
	Body    string
	At      time.Time
}

type SpecCheck struct {
	AttemptID int64 `gorm:"primaryKey;autoIncrement:false"`
	SpecID    int64
	Findings  json.RawMessage `gorm:"serializer:json"`
}

type ChangeList struct {
	ID        int64
	PieceID   int64
	AttemptID int64
	SpecID    int64
	Items     json.RawMessage `gorm:"serializer:json"`
	Clashes   json.RawMessage `gorm:"serializer:json"`
	Status    string          `gorm:"default:open"`
	At        time.Time
}

type Landing struct {
	ID       int64
	PieceID  int64
	ResultID int64
	Commit   string
	Base     string
	Status   string `gorm:"default:pending"`
	Detail   string
	At       time.Time
}

type Step struct {
	ID        int64
	AttemptID int64
	At        time.Time
	Kind      string
	Text      string
	Failed    bool
}

type PieceAfter struct {
	PieceID int64
	AfterID int64
}

type Concern struct {
	ID        int64
	ProjectID int64
	PieceID   int64
	AttemptID int64
	Commit    string
	Path      string
	Problem   string
	CreatedAt time.Time `gorm:"autoCreateTime:false"`
	ClearedAt *time.Time
}

func (Project) TableName() string      { return "projects" }
func (Run) TableName() string          { return "runs" }
func (Piece) TableName() string        { return "pieces" }
func (Spec) TableName() string         { return "specs" }
func (Requirement) TableName() string  { return "requirements" }
func (Worker) TableName() string       { return "workers" }
func (WorkerModel) TableName() string  { return "worker_models" }
func (WorkerCan) TableName() string    { return "worker_can" }
func (Job) TableName() string          { return "jobs" }
func (Attempt) TableName() string      { return "attempts" }
func (Plan) TableName() string         { return "plans" }
func (Result) TableName() string       { return "results" }
func (Test) TableName() string         { return "tests" }
func (WrongAnswer) TableName() string  { return "wrong_answers" }
func (Description) TableName() string  { return "descriptions" }
func (TestRun) TableName() string      { return "test_runs" }
func (TestResult) TableName() string   { return "test_results" }
func (Verdict) TableName() string      { return "verdicts" }
func (Objection) TableName() string    { return "objections" }
func (Transition) TableName() string   { return "transitions" }
func (ToolCall) TableName() string     { return "tool_calls" }
func (Ruling) TableName() string       { return "rulings" }
func (Conversation) TableName() string { return "conversations" }
func (Message) TableName() string      { return "messages" }
func (SpecCheck) TableName() string    { return "spec_checks" }
func (ChangeList) TableName() string   { return "change_lists" }
func (Landing) TableName() string      { return "landings" }
func (Step) TableName() string         { return "steps" }
func (PieceAfter) TableName() string   { return "piece_after" }
func (Concern) TableName() string      { return "concerns" }

// List is a list stored as JSON text. An empty one is stored as [].
type List[T any] []T

func (l List[T]) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal([]T(l))
	return string(b), err
}

func (l *List[T]) Scan(src any) error { return scanJSON(src, (*[]T)(l)) }

// Map is a map stored as JSON text. An empty one is stored as {}.
type Map[V any] map[string]V

func (m Map[V]) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(map[string]V(m))
	return string(b), err
}

func (m *Map[V]) Scan(src any) error { return scanJSON(src, (*map[string]V)(m)) }

func scanJSON(src, dst any) error {
	switch s := src.(type) {
	case nil:
		return nil
	case string:
		return json.Unmarshal([]byte(s), dst)
	case []byte:
		return json.Unmarshal(s, dst)
	}
	return fmt.Errorf("store: cannot read %T as JSON", src)
}
