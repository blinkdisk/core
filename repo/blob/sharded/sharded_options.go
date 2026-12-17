package sharded

// Options must be anonymously embedded in sharded provider options.
type Options struct {
	DirectoryShards []int `json:"dirShards"`
	ListParallelism int   `json:"listParallelism,omitempty"`
	RequireExisting bool  `json:"requireExisting,omitempty"`
}

// RequireExistingStorage prevents reads from creating a directory or shard
// parameters when checking a location that may not be a repository.
func (o *Options) RequireExistingStorage() {
	o.RequireExisting = true
}
