package machineinfo

import (
	"net/netip"
	"slices"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/netutil"
)

// SelectPrivateIP returns the private IP to report for this machine.
//
// Precedence:
//  1. providerPrivateIP from provider metadata (IMDS), reported as-is.
//  2. the RFC1918 IPv4 on the default-route interface.
//  3. the first RFC1918 IPv4 in nicInfo other than lepton0.
//  4. the remaining usable IPv4 on the default-route interface. Some hosts use
//     non-RFC1918 addresses on their LAN, which the NIC fallback cannot see.
//  5. the RFC1918 IPv4 on lepton0. This dummy interface may hold a stale
//     cluster IP during re-enrollment, so use it only when no host IP is found.
//  6. empty.
//
// publicIP is never returned from steps 2 or 4.
func SelectPrivateIP(providerPrivateIP string, publicIP string, nicInfo *apiv1.MachineNICInfo) string {
	return selectPrivateIP(providerPrivateIP, publicIP, nicInfo, nil, netutil.DefaultRouteHostIPv4)
}

func selectPrivateIP(
	providerPrivateIP string,
	publicIP string,
	nicInfo *apiv1.MachineNICInfo,
	nodeInternalIPs []netip.Addr,
	getDefaultRouteHostIPv4Func func() (netutil.InterfaceAddr, error),
) string {
	if providerPrivateIP != "" {
		return providerPrivateIP
	}

	hostIP, hostIPOK := usableDefaultRouteHostIPv4(publicIP, getDefaultRouteHostIPv4Func)
	// Some clusters use non-RFC1918 host addresses alongside private fabric
	// and pod networks. Only promote a route the Node confirms as internal.
	if hostIPOK && (hostIP.Addr.IsPrivate() || slices.Contains(nodeInternalIPs, hostIP.Addr)) {
		log.Logger.Infow("provider private IP not available, using default-route host IP",
			"ip", hostIP.Addr.String(),
			"interface", hostIP.Iface.Name)
		return hostIP.Addr.String()
	}

	var leptonIP string
	if nicInfo != nil {
		for _, iface := range nicInfo.PrivateIPInterfaces {
			if iface.IP == "" {
				continue
			}
			if iface.Addr.IsPrivate() && iface.Addr.Is4() {
				if iface.Interface == "lepton0" {
					if leptonIP == "" {
						leptonIP = iface.IP
					}
					continue
				}
				log.Logger.Infow("provider private IP not available, using local network interface", "ip", iface.IP, "interface", iface.Interface)
				return iface.IP
			}
		}
	}

	if hostIPOK {
		log.Logger.Infow("provider private IP and RFC1918 host interface IP not available, using default-route host IP",
			"ip", hostIP.Addr.String(),
			"interface", hostIP.Iface.Name)
		return hostIP.Addr.String()
	}
	if leptonIP != "" {
		log.Logger.Warnw("no host private IP found, falling back to lepton0", "ip", leptonIP)
	}
	return leptonIP
}

// usableDefaultRouteHostIPv4 returns the default-route host IPv4 when it is a
// usable unicast address distinct from the public IP.
func usableDefaultRouteHostIPv4(
	publicIP string,
	getDefaultRouteHostIPv4Func func() (netutil.InterfaceAddr, error),
) (netutil.InterfaceAddr, bool) {
	if getDefaultRouteHostIPv4Func == nil {
		return netutil.InterfaceAddr{}, false
	}
	hostIP, err := getDefaultRouteHostIPv4Func()
	if err != nil {
		log.Logger.Warnw("failed to find default-route host IP", "error", err)
		return netutil.InterfaceAddr{}, false
	}
	addr := hostIP.Addr
	if !addr.Is4() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
		log.Logger.Warnw("ignoring unusable default-route host IP", "ip", addr.String(), "interface", hostIP.Iface.Name)
		return netutil.InterfaceAddr{}, false
	}
	if pub, err := netip.ParseAddr(publicIP); err == nil && pub.Unmap() == addr {
		log.Logger.Warnw("ignoring default-route host IP equal to public IP", "ip", addr.String(), "interface", hostIP.Iface.Name)
		return netutil.InterfaceAddr{}, false
	}
	return hostIP, true
}
