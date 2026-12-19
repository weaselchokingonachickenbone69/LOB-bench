package main

// BuildJob is the JSON message consumed from the build-jobs topic.
type BuildJob struct {
	SubmissionID string `json:"submission_id"`
	ContestantID string `json:"contestant_id"`
	Language     string `json:"language"`
}

// ContainerReadyEvent is published to test-commands when a sandbox is up.
type ContainerReadyEvent struct {
	Event         string `json:"event"`
	SubmissionID  string `json:"submission_id"`
	ContestantID  string `json:"contestant_id"`
	ContainerIP   string `json:"container_ip"`
	ContainerPort int    `json:"container_port"`
	Status        string `json:"status"`
}

// ContainerCrashedEvent is published to test-commands when a sandbox dies unexpectedly.
type ContainerCrashedEvent struct {
	Event        string `json:"event"`
	SubmissionID string `json:"submission_id"`
	ContestantID string `json:"contestant_id"`
	Reason       string `json:"reason"`
}
