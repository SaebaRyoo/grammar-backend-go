package grammar

const repairGenerationInstructions = `
Repair rejectedQuestions per reviewFeedback. Keep the current scenarioPlan. When several alternatives fit, change the tested span or use different grammatical errors in the same construction. Keep the correct context when possible. Provide a complete new draft with segments for each requested index.`

type rejectedQuestion struct {
	Index    int          `json:"questionIndex"`
	Question wireQuestion `json:"draft"`
	Feedback string       `json:"reviewFeedback"`
}
