package infoblox

// WAPI object types.
const (
	wapiObjectHostRecord  = "record:host"
	wapiObjectNetworkView = "networkview"
	wapiObjectDNSView     = "view"
	wapiObjectNetwork     = "network"
	wapiObjectIPv6Network = "ipv6network"
)

// WAPI field names, used as search arguments and in request bodies.
const (
	wapiFieldName            = "name"
	wapiFieldView            = "view"
	wapiFieldNetworkView     = "network_view"
	wapiFieldNetwork         = "network"
	wapiFieldConfigureForDNS = "configure_for_dns"
	wapiFieldIPv4Addrs       = "ipv4addrs"
	wapiFieldIPv6Addrs       = "ipv6addrs"
	wapiFieldIPv4Addr        = "ipv4addr"
	wapiFieldIPv6Addr        = "ipv6addr"
)

// WAPI control arguments and their values.
const (
	wapiArgReturnFields = "_return_fields"
	wapiArgSchema       = "_schema"
	wapiArgProxySearch  = "_proxy_search"
	// wapiProxySearchGridMaster sends a search to the Grid Master.
	wapiProxySearchGridMaster = "GM"
)

// Suffixes of a list field in a PUT body: they add entries to the list or remove entries from it, instead of replacing it.
const (
	wapiListAdd    = "+"
	wapiListRemove = "-"
)

// wapiNextAvailableIPFormat is the address value that lets Infoblox pick the next free address of a subnet in a network view.
const wapiNextAvailableIPFormat = "func:nextavailableip:%s,%s"
