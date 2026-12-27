package main

// Values to set before deploying: your bucket and the app that hears about
// runs.
const (
	// bucketName is the S3 bucket that holds your videos, mounted read-only.
	bucketName   = "my-video-bucket"
	bucketRegion = "us-east-1"

	// callbackURL receives a signed POST when a run is retried or finishes.
	// Empty sends nothing.
	callbackURL = ""

	// openAIModel is any OpenAI model that supports structured outputs; each
	// run can override it.
	openAIModel = "gpt-6.1-sol"
)
