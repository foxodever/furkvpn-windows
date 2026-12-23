//go:build windows

package guard

import (
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	fwpuclnt                           = windows.NewLazySystemDLL("fwpuclnt.dll")
	procEngineOpen                     = fwpuclnt.NewProc("FwpmEngineOpen0")
	procEngineClose                    = fwpuclnt.NewProc("FwpmEngineClose0")
	procTransactionBegin               = fwpuclnt.NewProc("FwpmTransactionBegin0")
	procTransactionCommit              = fwpuclnt.NewProc("FwpmTransactionCommit0")
	procTransactionAbort               = fwpuclnt.NewProc("FwpmTransactionAbort0")
	procSubLayerAdd                    = fwpuclnt.NewProc("FwpmSubLayerAdd0")
	procFilterAdd                      = fwpuclnt.NewProc("FwpmFilterAdd0")
	procGetAppIDFromFileName           = fwpuclnt.NewProc("FwpmGetAppIdFromFileName0")
	procFreeMemory                     = fwpuclnt.NewProc("FwpmFreeMemory0")
	layerConnect4                      = windows.GUID{Data1: 0xc38d57d1, Data2: 0x05a7, Data3: 0x4c33, Data4: [8]byte{0x90, 0x4f, 0x7f, 0xbc, 0xee, 0xe6, 0x0e, 0x82}} // FWPM_LAYER_ALE_AUTH_CONNECT_V4
	layerConnect6                      = windows.GUID{Data1: 0x4a72393b, Data2: 0x319f, Data3: 0x44bc, Data4: [8]byte{0x84, 0xc3, 0xba, 0x54, 0xdc, 0xb3, 0xb6, 0xb4}} // FWPM_LAYER_ALE_AUTH_CONNECT_V6
	layerAccept4                       = windows.GUID{Data1: 0xe1cd9fe7, Data2: 0xf4b5, Data3: 0x4273, Data4: [8]byte{0x96, 0xc0, 0x59, 0x2e, 0x48, 0x7b, 0x86, 0x50}} // FWPM_LAYER_ALE_AUTH_RECV_ACCEPT_V4
	layerAccept6                       = windows.GUID{Data1: 0xa3b42c97, Data2: 0x9f04, Data3: 0x4672, Data4: [8]byte{0xb8, 0x7e, 0xce, 0xe9, 0xc4, 0x83, 0x25, 0x7f}} // FWPM_LAYER_ALE_AUTH_RECV_ACCEPT_V6
	fieldFlags                         = windows.GUID{Data1: 0x632ce23b, Data2: 0x5167, Data3: 0x435c, Data4: [8]byte{0x86, 0xd7, 0xe9, 0x03, 0x68, 0x4a, 0xa8, 0x0c}} // FWPM_CONDITION_FLAGS
	fieldAppID                         = windows.GUID{Data1: 0xd78e1e87, Data2: 0x8644, Data3: 0x4ea5, Data4: [8]byte{0x94, 0x37, 0xd8, 0x09, 0xec, 0xef, 0xc9, 0x71}} // FWPM_CONDITION_ALE_APP_ID
	fieldProtocol                      = windows.GUID{Data1: 0x3971ef2b, Data2: 0x623e, Data3: 0x4f9a, Data4: [8]byte{0x8c, 0xb1, 0x6e, 0x79, 0xb8, 0x06, 0xb9, 0xa7}} // FWPM_CONDITION_IP_PROTOCOL
	fieldLocalPort                     = windows.GUID{Data1: 0x0c1ba1af, Data2: 0x5765, Data3: 0x453f, Data4: [8]byte{0xaf, 0x22, 0xa8, 0xf7, 0x91, 0xac, 0x77, 0x5b}} // FWPM_CONDITION_IP_LOCAL_PORT, for ICMP its type
	fieldRemotePort                    = windows.GUID{Data1: 0xc35a604d, Data2: 0xd22b, Data3: 0x4e1a, Data4: [8]byte{0x91, 0xb4, 0x68, 0xf6, 0x74, 0xee, 0x67, 0x4b}} // FWPM_CONDITION_IP_REMOTE_PORT, for ICMP its code
	fieldRemoteAddress                 = windows.GUID{Data1: 0xb235ae9a, Data2: 0x1d64, Data3: 0x49b8, Data4: [8]byte{0xa4, 0x4c, 0x5f, 0xf3, 0xd9, 0x09, 0x50, 0x45}} // FWPM_CONDITION_IP_REMOTE_ADDRESS
	_                        [200]byte = [unsafe.Sizeof(filter{})]byte{}                                                                                               // FWPM_FILTER0 on 64-bit Windows
	_                        [40]byte  = [unsafe.Sizeof(condition{})]byte{}                                                                                            // FWPM_FILTER_CONDITION0
	_                        [72]byte  = [unsafe.Sizeof(session{})]byte{}                                                                                              // FWPM_SESSION0
	_                        [72]byte  = [unsafe.Sizeof(sublayer{})]byte{}                                                                                             // FWPM_SUBLAYER0
)

// fwptypes.h, fwpmtypes.h
const (
	authnWinNT          = 10 // RPC_C_AUTHN_WINNT
	sessionDynamic      = 1  // FWPM_SESSION_FLAG_DYNAMIC
	clearActionRight    = 8  // FWPM_FILTER_FLAG_CLEAR_ACTION_RIGHT
	typeUint8           = 1  // FWP_UINT8
	typeUint16          = 2  // FWP_UINT16
	typeUint32          = 3  // FWP_UINT32
	typeByteBlob        = 12 // FWP_BYTE_BLOB_TYPE
	typeV4AddrMask      = 0x100
	typeV6AddrMask      = 0x101
	matchEqual          = 0 // FWP_MATCH_EQUAL
	matchFlagsAllSet    = 6 // FWP_MATCH_FLAGS_ALL_SET
	flagLoopback        = 1 // FWP_CONDITION_FLAG_IS_LOOPBACK
	actionBlock         = 0x1001
	actionPermit        = 0x1002
	protoTCP            = 6
	protoUDP            = 17
	protoICMPv6         = 58
	sublayerWeight      = 0xffff
	weightSelf          = 15
	weightNoDNS         = 14
	weightNetwork       = 12
	weightLocalNetwork  = 10
	weightEverythingOff = 0
)

type displayData struct{ name, description *uint16 }

type byteBlob struct {
	size uint32
	data *byte
}

// value is FWP_VALUE0 and FWP_CONDITION_VALUE0: a number of 32 bits at most, or a pointer.
type value struct {
	typ uint32
	v   uintptr
}

type session struct {
	key            windows.GUID
	display        displayData
	flags          uint32
	txnWaitTimeout uint32
	processID      uint32
	sid            *windows.SID
	username       *uint16
	kernelMode     int32
}

type sublayer struct {
	key          windows.GUID
	display      displayData
	flags        uint32
	providerKey  *windows.GUID
	providerData byteBlob
	weight       uint16
}

type condition struct {
	field windows.GUID
	match uint32
	value value
}

type filter struct {
	key           windows.GUID
	display       displayData
	flags         uint32
	providerKey   *windows.GUID
	providerData  byteBlob
	layer         windows.GUID
	sublayer      windows.GUID
	weight        value
	numConditions uint32
	conditions    *condition
	actionType    uint32
	actionFilter  windows.GUID
	_             uint32 // the union that follows holds a UINT64 and starts at a multiple of 8
	context       windows.GUID
	reserved      *windows.GUID
	id            uint64
	effective     value
}

type v4AddrMask struct{ addr, mask uint32 }

type v6AddrMask struct {
	addr   [16]byte
	prefix uint8
}

// The local network: private and link-local addresses, multicast on the link, broadcast.
var localNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("224.0.0.0/24"), netip.MustParsePrefix("239.255.255.250/32"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("ff02::/16"),
}

func status(r1, _ uintptr, _ error) error {
	if r1 != 0 {
		return windows.Errno(r1)
	}
	return nil
}

func name(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}

func equal(field *windows.GUID, typ uint32, v uintptr) condition {
	return condition{field: *field, match: matchEqual, value: value{typ: typ, v: v}}
}

func open(strictDNS bool) (uintptr, error) {
	if err := fwpuclnt.Load(); err != nil {
		return 0, err
	}
	// The wait for another program's transaction stays Windows' default, so it can't last forever.
	s := session{display: displayData{name: name("FurkVPN Kill switch")}, flags: sessionDynamic}
	var engine uintptr
	if err := status(procEngineOpen.Call(0, authnWinNT, 0, uintptr(unsafe.Pointer(&s)), uintptr(unsafe.Pointer(&engine)))); err != nil {
		return 0, fmt.Errorf("FwpmEngineOpen0: %w", err)
	}
	if err := status(procTransactionBegin.Call(engine, 0)); err != nil {
		procEngineClose.Call(engine)
		return 0, fmt.Errorf("FwpmTransactionBegin0: %w", err)
	}
	// All at once: with half of the filters the service could be cut off from the servers.
	err := addFilters(engine, strictDNS)
	if err == nil {
		if err = status(procTransactionCommit.Call(engine)); err != nil {
			err = fmt.Errorf("FwpmTransactionCommit0: %w", err)
		}
	}
	if err != nil {
		procTransactionAbort.Call(engine)
		procEngineClose.Call(engine)
		return 0, err
	}
	return engine, nil
}

// closeFilters ends the session, and Windows deletes its filters.
func closeFilters(engine uintptr) { procEngineClose.Call(engine) }

func addFilters(engine uintptr, strictDNS bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exePath, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	var appID *byteBlob
	if err := status(procGetAppIDFromFileName.Call(uintptr(unsafe.Pointer(exePath)), uintptr(unsafe.Pointer(&appID)))); err != nil {
		return fmt.Errorf("FwpmGetAppIdFromFileName0: %w", err)
	}
	defer procFreeMemory.Call(uintptr(unsafe.Pointer(&appID)))

	layer := sublayer{display: displayData{name: name("FurkVPN Kill switch")}, weight: sublayerWeight}
	if layer.key, err = windows.GenerateGUID(); err != nil {
		return err
	}
	if err := status(procSubLayerAdd.Call(engine, uintptr(unsafe.Pointer(&layer)), 0)); err != nil {
		return fmt.Errorf("FwpmSubLayerAdd0: %w", err)
	}
	add := func(where *windows.GUID, what string, flags, action uint32, weight uint8, conditions ...condition) error {
		f := filter{
			display:       displayData{name: name("FurkVPN Kill switch: " + what)},
			flags:         flags,
			layer:         *where,
			sublayer:      layer.key,
			weight:        value{typ: typeUint8, v: uintptr(weight)},
			numConditions: uint32(len(conditions)),
			actionType:    action,
		}
		if len(conditions) > 0 {
			f.conditions = &conditions[0]
		}
		if err := status(procFilterAdd.Call(engine, uintptr(unsafe.Pointer(&f)), 0, 0)); err != nil {
			return fmt.Errorf("FwpmFilterAdd0 (%s): %w", what, err)
		}
		return nil
	}

	// The conditions hold addresses as plain numbers: what they point to must stay where it is.
	var pinner runtime.Pinner
	defer pinner.Unpin()
	var local4, local6 []condition
	for _, p := range localNetworks {
		if p.Addr().Is4() {
			a := p.Addr().As4()
			m := &v4AddrMask{addr: uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3]), mask: ^uint32(0) << (32 - p.Bits())}
			pinner.Pin(m)
			local4 = append(local4, equal(&fieldRemoteAddress, typeV4AddrMask, uintptr(unsafe.Pointer(m))))
		} else {
			m := &v6AddrMask{addr: p.Addr().As16(), prefix: uint8(p.Bits())}
			pinner.Pin(m)
			local6 = append(local6, equal(&fieldRemoteAddress, typeV6AddrMask, uintptr(unsafe.Pointer(m))))
		}
	}

	// In a sublayer the heaviest filter that matches decides. Conditions on one field match when
	// any of them does; conditions on different fields must all match.
	self := equal(&fieldAppID, typeByteBlob, uintptr(unsafe.Pointer(appID)))
	loopback := condition{field: fieldFlags, match: matchFlagsAllSet, value: value{typ: typeUint32, v: flagLoopback}}
	dns := []condition{equal(&fieldRemotePort, typeUint16, 53), equal(&fieldProtocol, typeUint8, protoUDP), equal(&fieldProtocol, typeUint8, protoTCP)}
	dhcp := []condition{equal(&fieldProtocol, typeUint8, protoUDP), equal(&fieldLocalPort, typeUint16, 68), equal(&fieldRemotePort, typeUint16, 67)}
	dhcp6 := []condition{equal(&fieldProtocol, typeUint8, protoUDP), equal(&fieldLocalPort, typeUint16, 546), equal(&fieldRemotePort, typeUint16, 547)}
	// Neighbor and multicast listener discovery: without them IPv6 loses the router and its addresses.
	discovery := []condition{equal(&fieldProtocol, typeUint8, protoICMPv6)}
	for _, icmpType := range []uintptr{130, 131, 132, 133, 134, 135, 136, 137, 143} {
		discovery = append(discovery, equal(&fieldLocalPort, typeUint16, icmpType))
	}

	for _, l := range []struct {
		key   *windows.GUID
		out   bool
		local []condition
		keep  [][]condition
	}{
		{&layerConnect4, true, local4, [][]condition{dhcp}},
		{&layerAccept4, false, local4, [][]condition{dhcp}},
		{&layerConnect6, true, local6, [][]condition{dhcp6, discovery}},
		{&layerAccept6, false, local6, [][]condition{dhcp6, discovery}},
	} {
		// The service's own connections out are let through whatever other filters (Windows
		// Firewall among them) say, as the tunnel's own filters do; connections in stay theirs to judge.
		var selfFlags uint32
		if l.out {
			selfFlags = clearActionRight
		}
		if err := add(l.key, "the service", selfFlags, actionPermit, weightSelf, self); err != nil {
			return err
		}
		if strictDNS && l.out {
			if err := add(l.key, "no DNS", 0, actionBlock, weightNoDNS, dns...); err != nil {
				return err
			}
		}
		if err := add(l.key, "this computer", 0, actionPermit, weightNetwork, loopback); err != nil {
			return err
		}
		for _, conditions := range l.keep {
			if err := add(l.key, "addresses of the network", 0, actionPermit, weightNetwork, conditions...); err != nil {
				return err
			}
		}
		if err := add(l.key, "the local network", 0, actionPermit, weightLocalNetwork, l.local...); err != nil {
			return err
		}
		if err := add(l.key, "nothing else", 0, actionBlock, weightEverythingOff); err != nil {
			return err
		}
	}
	return nil
}
