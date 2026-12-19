package main

// DispatchTestEvent is consumed from test-commands to start load generation.
type DispatchTestEvent struct {
	Event           string   `json:"event"`
	TestID          string   `json:"test_id"`
	ContestantID    string   `json:"contestant_id"`
	TargetIP        string   `json:"target_ip"`
	TargetPort      int      `json:"target_port"`
	DurationSeconds int      `json:"duration_seconds"`
	BotCount        int      `json:"bot_count"`
	BotPersonas     []string `json:"bot_personas"`
}

// StopTestEvent halts a running test.
type StopTestEvent struct {
	Event  string `json:"event"`
	TestID string `json:"test_id"`
	Reason string `json:"reason"`
}

// ContainerCrashedEvent stops all running tests for a contestant.
type ContainerCrashedEvent struct {
	Event        string `json:"event"`
	SubmissionID string `json:"submission_id"`
	ContestantID string `json:"contestant_id"`
	Reason       string `json:"reason"`
}
