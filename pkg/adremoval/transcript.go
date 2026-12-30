package adremoval

// Segment is a timestamped piece of transcribed speech
type Segment struct {
	Start               float64 `json:"start"`
	End                 float64 `json:"end"`
	Text                string  `json:"text"`
	Language            string  `json:"language"`
	LanguageProbability float64 `json:"language_probability"`
}

type Transcript struct {
	Duration float64   `json:"duration"`
	Segments []Segment `json:"segments"`
}
