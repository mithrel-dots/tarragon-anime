package tarragon

type Message struct {
	Type     string `json:"type"`
	Name     string `json:"name,omitempty"`
	QueryID  string `json:"query_id,omitempty"`
	Text     string `json:"text,omitempty"`
	ResultID string `json:"result_id,omitempty"`
	Action   string `json:"action,omitempty"`
	ActionID string `json:"action_id,omitempty"`
	Plugin   string `json:"plugin,omitempty"`

	// Only the daemon can admit a selection and capture its target.
	admitted bool
	target   selection
}

type Action struct {
	Name        string       `json:"name"`
	Type        string       `json:"type,omitempty"`
	Query       string       `json:"query,omitempty"`
	Destination *Destination `json:"destination,omitempty"`
	Title       string       `json:"title,omitempty"`
}

type Destination struct {
	Plugin string `json:"plugin"`
	Text   string `json:"text"`
}

type ResultRef struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type Result struct {
	ID          string     `json:"id"`
	Label       string     `json:"label"`
	Description string     `json:"description,omitempty"`
	Score       float64    `json:"score,omitempty"`
	Icon        string     `json:"icon,omitempty"`
	Category    string     `json:"category,omitempty"`
	PreviewPath string     `json:"preview_path,omitempty"`
	Ref         *ResultRef `json:"ref,omitempty"`
	Actions     []Action   `json:"actions,omitempty"`

	target selection
}

type Payload struct {
	Ordered bool     `json:"ordered,omitempty"`
	Results []Result `json:"results"`
}

type response struct {
	Type    string  `json:"type"`
	QueryID string  `json:"query_id"`
	Live    bool    `json:"live,omitempty"`
	Final   bool    `json:"final,omitempty"`
	Data    Payload `json:"data"`
}

type selectResponse struct {
	Type     string      `json:"type"`
	ActionID string      `json:"action_id,omitempty"`
	Success  bool        `json:"success"`
	Message  string      `json:"message"`
	Next     *actionNext `json:"next,omitempty"`
}

type actionNext struct {
	Type string `json:"type"`
}

type actionProgress struct {
	Type     string `json:"type"`
	ActionID string `json:"action_id"`
	Message  string `json:"message"`
}
