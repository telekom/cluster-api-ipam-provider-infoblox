package infoblox

// WAPI object types.
const (
	wapiObjectNetworkView = "networkview"
	wapiObjectDNSView     = "view"
	wapiObjectNetwork     = "network"
	wapiObjectIPv6Network = "ipv6network"
)

// WAPI field names, used as search arguments and in request bodies.
const (
	wapiFieldName        = "name"
	wapiFieldNetworkView = "network_view"
	wapiFieldNetwork     = "network"
)

// WAPI control arguments and their values.
const (
	wapiArgSchema      = "_schema"
	wapiArgProxySearch = "_proxy_search"
	// wapiProxySearchGridMaster sends a search to the Grid Master.
	wapiProxySearchGridMaster = "GM"
)
