package files

// ErrorKind classifies a failure and maps it to the HTTP status the transport returns.
type ErrorKind int

const (
	// ErrInvalidPath indicates a lexically unsafe path, a symlink, .git, or an escape outside root (HTTP 400).
	ErrInvalidPath ErrorKind = iota + 1
	// ErrNotFound indicates the path is valid and inside root but has no entry of the requested kind (HTTP 404).
	ErrNotFound
	// ErrTooLarge is reserved for transports that cannot carry a response (HTTP 413).
	ErrTooLarge
	// ErrInternal indicates a git or filesystem failure not caused by the caller (HTTP 500).
	ErrInternal
)

// Status returns the HTTP status code associated with this error kind.
func (k ErrorKind) Status() int {
	switch k {
	case ErrInvalidPath:
		return 400
	case ErrNotFound:
		return 404
	case ErrTooLarge:
		return 413
	case ErrInternal:
		return 500
	default:
		return 500
	}
}

// Error is the single failure type raised by this package, carrying an HTTP status classification.
type Error struct {
	Kind    ErrorKind
	Message string
	Cause   error
}

// NewError creates a new classified Error.
func NewError(kind ErrorKind, message string, cause error) *Error {
	return &Error{Kind: kind, Message: message, Cause: cause}
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.Cause
}

// Status returns the HTTP status code for this error.
func (e *Error) Status() int {
	return e.Kind.Status()
}

func invalidPathError(message string) *Error {
	return NewError(ErrInvalidPath, message, nil)
}

func notFoundError(message string) *Error {
	return NewError(ErrNotFound, message, nil)
}

func internalError(message string, cause error) *Error {
	return NewError(ErrInternal, message, cause)
}
