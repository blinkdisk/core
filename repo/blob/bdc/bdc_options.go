package bdc

import "github.com/blinkdisk/core/repo/blob/throttling"

// Options defines options for BlinkCloud storage.
type Options struct {
	// URL is the host URL for the BlinkCloud service.
	URL string `json:"url"`

	// Token is used for authentication with the BlinkCloud service.
	Token string `json:"token" blinkdisk:"sensitive"`

	// Version is used to specify the BlinkCloud API version.
	Version int `json:"version"`

	throttling.Limits
}
