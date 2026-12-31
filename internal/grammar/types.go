package grammar

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"gorm.io/gorm"
	"time"
)

type Store struct {
	DB            *sql.DB
	ORM           *gorm.DB
	RetentionDays int
}
type CleanupResult struct {
	Vocabulary  int  `json:"vocabulary"`
	Expressions int  `json:"expressions"`
	DryRun      bool `json:"dryRun"`
	Sessions    int  `json:"sessions"`
	Questions   int  `json:"questions"`
	Batches     int  `json:"batches"`
}
type APIError struct {
	Status        int
	Message, Code string
}

func (e *APIError) Error() string { return e.Message }
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type User struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"isAdmin,omitempty"`
}
type Identity struct {
	Owner string
	User  *User
}
type Exercise struct {
	origin      *questionOrigin
	ID          string             `json:"id"`
	RuleID      int                `json:"ruleId"`
	SectionID   string             `json:"sectionId"`
	Sentence    string             `json:"sentence"`
	Options     []string           `json:"options"`
	Answer      int                `json:"answer"`
	Explanation string             `json:"explanation"`
	Structure   *SentenceStructure `json:"structure,omitempty"`
}
type Attempt struct {
	QuestionID  string      `json:"questionId"`
	RuleID      int         `json:"ruleId,omitempty"`
	Choice      int         `json:"choice"`
	Correct     bool        `json:"correct"`
	Answer      int         `json:"answer"`
	Explanation string      `json:"explanation"`
	AnsweredAt  time.Time   `json:"answeredAt"`
	Glosses     []wordGloss `json:"glosses,omitempty"`
	completed   string
}
type GenerationPlan struct {
	Input      TrainingInput    `json:"input"`
	Allocation []RuleAllocation `json:"allocation"`
	Vocabulary []VocabularyUnit `json:"vocabulary,omitempty"`
	// Sorted original positions still awaiting an approved exercise.
	Remaining []int `json:"remaining,omitempty"`
	// Failed positions rotate behind untried ones, including across restarts.
	Deferred []int `json:"deferred,omitempty"`
	// Older sessions may have reviewed four-choice drafts awaiting annotation.
	AwaitingStructure map[int]wireQuestion `json:"awaitingStructure,omitempty"`
}

type Session struct {
	Billing          *TrainingBilling `json:"billing,omitempty"`
	GenerationPlan   *GenerationPlan  `json:"-"`
	GenerationStatus string           `json:"generationStatus"`
	GenerationError  string           `json:"generationError"`
	ID               string           `json:"id"`
	Owner            string           `json:"-"`
	RuleIDs          []int            `json:"ruleIds"`
	SectionIDs       []string         `json:"sectionIds"`
	Scene            string           `json:"scene"`
	Scenes           []string         `json:"scenes"`
	CustomScene      string           `json:"customScene"`
	Provider         string           `json:"provider"`
	Questions        []Exercise       `json:"questions"`
	Attempts         []Attempt        `json:"attempts"`
	CreatedAt        time.Time        `json:"createdAt"`
	CompletedAt      *time.Time       `json:"completedAt"`
	ExpiresAt        time.Time        `json:"expiresAt"`
	PurgedAt         *time.Time       `json:"purgedAt"`
	QuestionCount    int              `json:"questionCount"`
}
type TrainingSummary struct {
	ID            string     `json:"id"`
	RuleIDs       []int      `json:"ruleIds"`
	SectionIDs    []string   `json:"sectionIds"`
	Scene         string     `json:"scene"`
	Scenes        []string   `json:"scenes"`
	CustomScene   string     `json:"customScene"`
	Provider      string     `json:"provider"`
	CreatedAt     time.Time  `json:"createdAt"`
	CompletedAt   *time.Time `json:"completedAt"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	Expired       bool       `json:"expired"`
	QuestionCount int        `json:"questionCount"`
	AnsweredCount int        `json:"answeredCount"`
	CorrectCount  int        `json:"correctCount"`
}
type Accuracy struct {
	Correct int `json:"correct"`
	Total   int `json:"total"`
}
type RuleAccuracy struct {
	RuleID  int      `json:"ruleId"`
	History Accuracy `json:"history"`
	Today   Accuracy `json:"today"`
}
type RuleAllocation struct {
	RuleID int `json:"ruleId"`
	Count  int `json:"count"`
}
type TrainingInput struct {
	RuleIDs     []int            `json:"ruleIds"`
	SectionIDs  []string         `json:"sectionIds"`
	Scene       string           `json:"scene"`
	Scenes      []string         `json:"scenes"`
	CustomScene string           `json:"customScene"`
	Provider    string           `json:"provider"`
	Count       int              `json:"count"`
	TimeZone    string           `json:"timeZone"`
	Allocation  []RuleAllocation `json:"-"`
	// Server-owned vocabulary selections, one per position across all batches.
	vocabulary []VocabularyUnit
	// Internal refill state; never accepted from an HTTP request.
	deferred          []int
	retryWindow       bool
	awaitingStructure map[int]wireQuestion
	// The allocated rule for each question in this batch.
	ruleOrder []int
}
type Section struct {
	ID    string       `json:"id"`
	Title string       `json:"title"`
	Text  string       `json:"text"`
	HTML  string       `json:"html"`
	Check *LessonCheck `json:"check,omitempty"`
}
type LessonCheck struct {
	Options []string `json:"options"`
}
type Rule struct {
	AITrainingOnly bool      `json:"aiTrainingOnly,omitempty"`
	MergedInto     int       `json:"mergedInto,omitempty"`
	ID             int       `json:"id"`
	Slug           string    `json:"slug"`
	Title          string    `json:"title"`
	Level          string    `json:"level"`
	Sections       []Section `json:"sections"`
}
type Content struct {
	Rules []Rule `json:"rules"`
}

// SceneList keeps old single-scenario records and requests readable.
func SceneList(scene string, scenes []string) []string {
	if len(scenes) > 0 {
		return append([]string(nil), scenes...)
	}
	if scene != "" {
		return []string{scene}
	}
	return []string{}
}

// Never expose the answer key of unanswered questions to any client.
func PublicSession(s *Session) map[string]any {
	return sentenceGlossary(nil).publicSession(s)
}

func (d sentenceGlossary) publicSession(s *Session) map[string]any {
	qs := make([]map[string]any, 0, len(s.Questions))
	for _, q := range s.Questions {
		item := map[string]any{"id": q.ID, "ruleId": q.RuleID, "sectionId": q.SectionID, "sentence": q.Sentence, "options": q.Options}
		if q.Structure != nil {
			item["structure"] = q.Structure
		}
		if glosses := d.question(q.Sentence, q.Options); glosses != nil {
			item["glosses"] = glosses
		}
		qs = append(qs, item)
	}
	attempts := make([]Attempt, 0, len(s.Attempts))
	for _, attempt := range s.Attempts {
		attempts = append(attempts, d.graded(attempt))
	}
	return map[string]any{"id": s.ID, "ruleIds": s.RuleIDs, "sectionIds": s.SectionIDs, "scene": s.Scene, "scenes": SceneList(s.Scene, s.Scenes), "customScene": s.CustomScene, "provider": s.Provider, "questions": qs, "attempts": attempts, "createdAt": s.CreatedAt, "completedAt": s.CompletedAt, "expiresAt": s.ExpiresAt, "questionCount": s.QuestionCount, "purgedAt": s.PurgedAt, "generatedCount": len(s.Questions), "generationStatus": s.GenerationStatus, "generationError": s.GenerationError, "billing": s.Billing}
}
