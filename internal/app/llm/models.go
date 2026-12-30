package llm

// Every model the app calls and which one does what. These are the defaults: the admin panel (/panel/ai) can move
// any role to another provider, model or effort without a deploy. Change defaults here, not at call sites.

const (
	haiku = "anthropic/claude-haiku-5.5"
	luna  = "openai/gpt-6-luna"
	sol   = "openai/gpt-6.1-sol"
)

// Roles, the keys the admin panel settings are stored under.
const (
	RoleDasyra        = "dasyra"
	RoleCheckIn       = "dasyra_check_in"
	RoleReminder      = "dasyra_reminder"
	RoleReflection    = "reflection"
	RoleWebSearch     = "web_search"
	RoleTextReader    = "text_reader"
	RoleTranscription = "transcription"
	RoleEmbedding     = "embedding"
	RoleCheckInGate   = "check_in_gate"
	RoleExpert        = "expert"
	RoleBrowser       = "browser"
	RoleBrowserExpert = "browser_expert"
)

// Model is a model with the reasoning effort a role runs it at.
type Model struct {
	Role   string
	ID     string
	Effort string // none, low, medium, high
}

var (
	// Dasyra herself in the chat: replies to the user. Haiku costs the same as Luna and followed the prompt
	// better on the testers' problem cases; on medium it recapped in circles and skipped memory saves, so high
	Dasyra = Model{RoleDasyra, haiku, "high"}
	// Dasyra writing first at the check-in hours, most runs end in NO_MESSAGE
	DasyraCheckIn = Model{RoleCheckIn, haiku, "high"}
	// Dasyra on a due event: reminders, digests and regular tasks
	DasyraReminder = Model{RoleReminder, haiku, "high"}
	// Nightly memory upkeep
	Reflection = Model{RoleReflection, haiku, "medium"}
	// Answer synthesis and evidence evaluation in web_search answer/research modes
	WebSearch = Model{RoleWebSearch, luna, "low"}
	// Cheap pass over pages and documents for web_fetch and read_document, raw text never reaches Dasyra
	TextReader = Model{RoleTextReader, luna, "low"}
	// Transcription turns voice messages, audio files and video notes into text, about $0.0002 per minute
	Transcription = Model{Role: RoleTranscription, ID: "openai/whisper-large-v3-turbo"}
	// Embedding turns memories and messages into vectors, so a memory is found by meaning and in any language:
	// about $0.02 per million tokens
	Embedding = Model{Role: RoleEmbedding, ID: "openai/text-embedding-3-small"}
	// CheckInGate asks before a check-in whether there is anything to say: a decision model answers with a probability,
	// no text, $0.02 per million input tokens. Off until turned on in the panel; only OpenRouter serves decision models
	CheckInGate = Model{Role: RoleCheckInGate, ID: "perplexity/pplx-decider-v1.1-27b"}
	// Expert answers when the user asks Dasyra to ask the expert: a big model without her rules and style,
	// with the web, its answer goes to the user instead of hers
	Expert = Model{RoleExpert, sol, "medium"}
	// Browser clicks through a site for web_fetch when the page alone does not answer: many steps with whole pages in each
	Browser = Model{RoleBrowser, luna, "low"}
	// BrowserExpert does the same when the task is to choose: it also decides what to open, so it runs the whole task
	// Sonnet chose better but cost about 25x more per question, set it in the panel where that is fine
	BrowserExpert = Model{RoleBrowserExpert, haiku, "high"}
)

// Models are all the roles with their defaults, in the order the admin panel shows them.
var Models = []Model{Dasyra, DasyraCheckIn, DasyraReminder, Reflection, WebSearch, TextReader, Transcription, Embedding, CheckInGate, Expert, Browser, BrowserExpert}
