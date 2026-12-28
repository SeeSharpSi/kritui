package templates

// ProviderModel is one discoverable model on a provider. Disabled models stay
// listed in settings so they can be re-enabled, but are hidden from pickers.
type ProviderModel struct {
	Name     string
	Disabled bool
}

// ProviderCard is one editable model provider in account settings. ReadOnly
// cards come from process environment or legacy storage and cannot be edited.
type ProviderCard struct {
	ID               int64
	Name             string
	Endpoint         string
	APIKeyConfigured bool
	ReadOnly         bool
	Models           []ProviderModel
}
