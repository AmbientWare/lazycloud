package highlights

// Clip is one highlight as files to share.
type Clip struct {
	Number       int     `json:"number"`
	Title        string  `json:"title"`
	Reason       string  `json:"reason"`
	StartSeconds float64 `json:"start_seconds"`
	EndSeconds   float64 `json:"end_seconds"`
	VideoURL     string  `json:"video_url"`
	ThumbnailURL string  `json:"thumbnail_url"`
}

// Manifest is the plan plus a share link per clip.
type Manifest struct {
	VideoKey        string    `json:"video_key"`
	DurationSeconds float64   `json:"duration_seconds"`
	Language        string    `json:"language"`
	Model           string    `json:"model"`
	Summary         string    `json:"summary"`
	Chapters        []Chapter `json:"chapters"`
	Clips           []Clip    `json:"clips"`
	// FailedHighlights are the picks whose clip failed after its retries; the
	// rest of the run still counts.
	FailedHighlights []Highlight `json:"failed_highlights"`
}

// Run is what a finished run hands back.
type Run struct {
	ManifestURL string   `json:"manifest_url"`
	Manifest    Manifest `json:"manifest"`
}
