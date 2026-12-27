package proto

// What the node asks central about an inquiry run's reading (ADR-0130 point 6, SM-INQ-010 and SM-INQ-012). The node serves
// repo_list, repo_read and repo_search itself. Before it opens a repository it asks for the scope, and before it returns
// anything it has central record the read. Without that record there is no content.
//
// These are messages of the node and no tools: the model has no way to send one. Central authenticates the run on every
// call and answers only for a live run of kind inquiry. A node too old for the locked launch never gets such a run, so the
// messages need no minor of their own.
const (
	TypeInquiryCall  = "inquiry.call"  // node → central
	TypeInquiryReply = "inquiry.reply" // central → node
)

// InquiryCall operations.
const (
	InquirySources = "sources" // what to fetch before the run starts
	InquiryPin     = "pin"     // the commits it fetched, which the inquiry keeps
	InquiryScopeOp = "scope"   // what may be read, as of now
	InquiryRecord  = "record"  // one tool call's reads, before they are delivered
)

// Kinds of a recorded read.
const (
	ReadFile    = "file"
	ReadSearch  = "search_match"
	ReadListing = "listing" // file names only
)

// InquiryCall is one request.
type InquiryCall struct {
	CallID   string        `json:"call_id"`
	RunID    string        `json:"run_id"`
	RunToken string        `json:"run_token"`
	Op       string        `json:"op"`
	Pins     []InquiryRev  `json:"pins,omitempty"`
	Record   *InquiryReads `json:"record,omitempty"`
}

// InquiryReply answers an InquiryCall. With an Error nothing else is set, and the node delivers nothing.
type InquiryReply struct {
	CallID  string          `json:"call_id"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"`
	Sources []InquirySource `json:"sources,omitempty"`
	Scope   *InquiryScope   `json:"scope,omitempty"`
	// ReadID is the number of the first recorded read; the others follow it one by one.
	ReadID int64 `json:"read_id,omitempty"`
}

// InquiryRev is a repository's commit.
type InquiryRev struct {
	RepositoryID string `json:"repository_id"`
	Commit       string `json:"commit"`
}

// InquirySource is a repository to fetch: at Commit when the inquiry is pinned already, else at the head of Branch.
type InquirySource struct {
	Repository RepoSource `json:"repository"`
	Branch     string     `json:"branch"`
	Commit     string     `json:"commit,omitempty"`
}

// InquiryScope is what an inquiry may read now.
type InquiryScope struct {
	// Version is the settings' version. A record names it, and one made under other settings is refused.
	Version      int64               `json:"version"`
	Level        string              `json:"level"`
	DeniedPaths  []string            `json:"denied_paths"`
	Repositories []InquiryRepository `json:"repositories"`
	ReadsLeft    int64               `json:"reads_left"`
	BytesLeft    int64               `json:"bytes_left"`
}

// InquiryRepository is a readable repository under its public label, at the commit the inquiry is pinned to.
type InquiryRepository struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Commit      string   `json:"commit"`
	ListedPaths []string `json:"listed_paths"`
}

// InquiryReads are the reads of one tool call in one repository. A listing and a search without a hit have no items.
type InquiryReads struct {
	Version      int64         `json:"version"`
	RepositoryID string        `json:"repository_id"`
	Commit       string        `json:"commit"`
	Kind         string        `json:"kind"`
	Bytes        int64         `json:"bytes,omitempty"` // of a listing
	Items        []InquiryRead `json:"items,omitempty"`
}

// InquiryRead is a range of lines of one file, as it is delivered.
type InquiryRead struct {
	Path     string `json:"path"`
	BlobID   string `json:"blob_id"`
	LineFrom int64  `json:"line_from"`
	LineTo   int64  `json:"line_to"`
	Bytes    int64  `json:"bytes"`
}
