package nofxos

// ResolveClient returns a nofxos data client. The claw402 paid transport was
// removed in P2, so the client currently has no working route: every data
// request fails with ErrDataUnavailable and callers degrade to no-data. A
// local data source replaces the upstream API in P6. The walletKey argument
// is accepted for call-site compatibility and ignored.
func ResolveClient(walletKey string) *Client {
	return NewClient(DefaultBaseURL, DefaultAuthKey)
}
