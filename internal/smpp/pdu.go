// Package smpp is an SMPP 3.4 client and a simulated message centre (SMSC) for tests.
package smpp

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

const (
	respBit            = 0x80000000
	GenericNack        = 0x80000000
	BindReceiver       = 0x00000001
	BindTransmitter    = 0x00000002
	QuerySM            = 0x00000003
	SubmitSM           = 0x00000004
	DeliverSM          = 0x00000005
	Unbind             = 0x00000006
	ReplaceSM          = 0x00000007
	CancelSM           = 0x00000008
	BindTransceiver    = 0x00000009
	Outbind            = 0x0000000B
	EnquireLink        = 0x00000015
	SubmitMulti        = 0x00000021
	AlertNotification  = 0x00000102
	DataSM             = 0x00000103
	maxPDU             = 64 << 10
	StatusOK           = 0x00
	StatusInvalidCmd   = 0x03
	StatusNotBound     = 0x04
	StatusAlreadyBound = 0x05
	StatusSystemError  = 0x08
	StatusBindFailed   = 0x0D
	StatusPassword     = 0x0E
	StatusSystemID     = 0x0F
	StatusQueueFull    = 0x14
	StatusSubmitFail   = 0x45
	StatusThrottled    = 0x58
)

var commands = map[uint32]string{
	BindReceiver: "bind_receiver", BindTransmitter: "bind_transmitter", QuerySM: "query_sm", SubmitSM: "submit_sm", DeliverSM: "deliver_sm", Unbind: "unbind", ReplaceSM: "replace_sm",
	CancelSM: "cancel_sm", BindTransceiver: "bind_transceiver", Outbind: "outbind", EnquireLink: "enquire_link", SubmitMulti: "submit_multi", AlertNotification: "alert_notification", DataSM: "data_sm",
}

func CommandName(c uint32) string {
	if c == GenericNack {
		return "generic_nack"
	}
	n, ok := commands[c&^respBit]
	if !ok {
		return fmt.Sprintf("0x%08X", c)
	}
	if c&respBit != 0 {
		n += "_resp"
	}
	return n
}

var statuses = map[uint32]string{
	0x00: "ESME_ROK", 0x01: "ESME_RINVMSGLEN", 0x02: "ESME_RINVCMDLEN", 0x03: "ESME_RINVCMDID", 0x04: "ESME_RINVBNDSTS", 0x05: "ESME_RALYBND", 0x06: "ESME_RINVPRTFLG", 0x07: "ESME_RINVREGDLVFLG",
	0x08: "ESME_RSYSERR", 0x0A: "ESME_RINVSRCADR", 0x0B: "ESME_RINVDSTADR", 0x0C: "ESME_RINVMSGID", 0x0D: "ESME_RBINDFAIL", 0x0E: "ESME_RINVPASWD", 0x0F: "ESME_RINVSYSID", 0x11: "ESME_RCANCELFAIL",
	0x13: "ESME_RREPLACEFAIL", 0x14: "ESME_RMSGQFUL", 0x15: "ESME_RINVSERTYP", 0x33: "ESME_RINVNUMDESTS", 0x34: "ESME_RINVDLNAME", 0x40: "ESME_RINVDESTFLAG", 0x42: "ESME_RINVSUBREP",
	0x43: "ESME_RINVESMCLASS", 0x44: "ESME_RCNTSUBDL", 0x45: "ESME_RSUBMITFAIL", 0x48: "ESME_RINVSRCTON", 0x49: "ESME_RINVSRCNPI", 0x50: "ESME_RINVDSTTON", 0x51: "ESME_RINVDSTNPI", 0x53: "ESME_RINVSYSTYP",
	0x54: "ESME_RINVREPFLAG", 0x55: "ESME_RINVNUMMSGS", 0x58: "ESME_RTHROTTLED", 0x61: "ESME_RINVSCHED", 0x62: "ESME_RINVEXPIRY", 0x63: "ESME_RINVDFTMSGID", 0x64: "ESME_RX_T_APPN", 0x65: "ESME_RX_P_APPN",
	0x66: "ESME_RX_R_APPN", 0x67: "ESME_RQUERYFAIL", 0xC0: "ESME_RINVOPTPARSTREAM", 0xC1: "ESME_ROPTPARNOTALLWD", 0xC2: "ESME_RINVPARLEN", 0xC3: "ESME_RMISSINGOPTPARAM", 0xC4: "ESME_RINVOPTPARAMVAL",
	0xFE: "ESME_RDELIVERYFAILURE", 0xFF: "ESME_RUNKNOWNERR",
}

// meanings explain the statuses that testers meet most often.
var meanings = map[uint32]string{
	0x01: "the message is too long", 0x04: "the bind does not allow this", 0x05: "already bound", 0x08: "error in the message centre", 0x0A: "the sender is not accepted", 0x0B: "the number is not accepted",
	0x0D: "the bind was refused, often because too many are open", 0x0E: "wrong password", 0x0F: "unknown system id", 0x14: "the queue of the message centre is full", 0x15: "wrong service type",
	0x45: "the message was refused", 0x48: "wrong TON of the sender", 0x49: "wrong NPI of the sender", 0x50: "wrong TON of the number", 0x51: "wrong NPI of the number", 0x53: "wrong system type",
	0x58: "sent faster than allowed", 0x61: "wrong scheduled time", 0x62: "wrong validity", 0xC3: "an optional parameter is missing", 0xC4: "wrong value in an optional parameter",
}

func StatusName(s uint32) string {
	if n, ok := statuses[s]; ok {
		return n
	}
	return fmt.Sprintf("0x%08X", s)
}

func StatusText(s uint32) string {
	t := fmt.Sprintf("%s (0x%02X)", StatusName(s), s)
	if m := meanings[s]; m != "" {
		t += ", " + m
	}
	return t
}

// Statuses lists codes and names for the page.
func Statuses() []map[string]any {
	var out []map[string]any
	for _, k := range slices.Sorted(maps.Keys(statuses)) {
		out = append(out, map[string]any{"code": k, "name": statuses[k], "meaning": meanings[k]})
	}
	return out
}

const (
	tagReceiptedID  = 0x001E
	tagSARRef       = 0x020C
	tagSARTotal     = 0x020E
	tagSARSeq       = 0x020F
	tagSCVersion    = 0x0210
	tagNetworkError = 0x0423
	tagPayload      = 0x0424
	tagMessageState = 0x0427
)

var tags = map[uint16]string{
	tagReceiptedID: "receipted_message_id", tagSARRef: "sar_msg_ref_num", tagSARTotal: "sar_total_segments", tagSARSeq: "sar_segment_seqnum", tagSCVersion: "sc_interface_version", tagNetworkError: "network_error_code",
	tagPayload: "message_payload", tagMessageState: "message_state", 0x0005: "dest_addr_subunit", 0x0204: "user_message_reference", 0x000D: "source_addr_subunit", 0x0019: "payload_type", 0x001D: "additional_status_info_text",
	0x0202: "source_subaddress", 0x0203: "dest_subaddress", 0x0381: "callback_num", 0x0425: "delivery_failure_reason", 0x0426: "more_messages_to_send", 0x0420: "dpf_result", 0x1400: "DLT entity id", 0x1401: "DLT template id", 0x1402: "DLT telemarketer id",
}

var states = map[byte]string{1: "ENROUTE", 2: "DELIVRD", 3: "EXPIRED", 4: "DELETED", 5: "UNDELIV", 6: "ACCEPTD", 7: "UNKNOWN", 8: "REJECTD"}

type TLV struct {
	Tag   uint16
	Value []byte
}

type PDU struct {
	Cmd, Status, Seq uint32
	Body             []byte
}

func (p *PDU) size() int { return 16 + len(p.Body) }

// Bytes is the PDU as it is sent.
func (p *PDU) Bytes() []byte { return p.append(make([]byte, 0, p.size())) }

func (p *PDU) append(b []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(p.size()))
	b = binary.BigEndian.AppendUint32(b, p.Cmd)
	b = binary.BigEndian.AppendUint32(b, p.Status)
	b = binary.BigEndian.AppendUint32(b, p.Seq)
	return append(b, p.Body...)
}

func readPDU(r *bufio.Reader) (*PDU, error) {
	var h [16]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n < 16 || n > maxPDU {
		return nil, fmt.Errorf("the other side sent an invalid PDU length (%d); is this an SMPP port?", n)
	}
	p := &PDU{Cmd: binary.BigEndian.Uint32(h[4:]), Status: binary.BigEndian.Uint32(h[8:]), Seq: binary.BigEndian.Uint32(h[12:]), Body: make([]byte, n-16)}
	_, err := io.ReadFull(r, p.Body)
	return p, err
}

/* ---------------------------------------------------------------- encoding */

func latin1(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xFF || r == 0 {
			r = '?'
		}
		out = append(out, byte(r))
	}
	return out
}

// cstr appends s and a zero byte. limit is the size of the field with the zero; 0 sends everything.
func cstr(b []byte, s string, limit int) []byte {
	v := latin1(s)
	if limit > 0 && len(v) > limit-1 {
		v = v[:limit-1]
	}
	return append(append(b, v...), 0)
}

func appendTLVs(b []byte, l []TLV) []byte {
	for _, t := range l {
		b = binary.BigEndian.AppendUint16(b, t.Tag)
		b = binary.BigEndian.AppendUint16(b, uint16(len(t.Value)))
		b = append(b, t.Value...)
	}
	return b
}

// SM holds the fields of submit_sm, deliver_sm and data_sm.
type SM struct {
	ServiceType        string
	SourceTON          byte
	SourceNPI          byte
	Source             string
	DestTON            byte
	DestNPI            byte
	Dest               string
	ESM                byte
	ProtocolID         byte
	Priority           byte
	Schedule           string
	Validity           string
	RegisteredDelivery byte
	Replace            byte
	DataCoding         byte
	DefaultMsgID       byte
	Message            []byte
	TLVs               []TLV
}

var errLong = errors.New("the text of one PDU is longer than 254 bytes; send it as message_payload")

func (m *SM) encode() ([]byte, error) {
	if len(m.Message) > 254 {
		return nil, errLong
	}
	b := make([]byte, 0, 64+len(m.Source)+len(m.Dest)+len(m.Message))
	b = cstr(b, m.ServiceType, 6)
	b = append(b, m.SourceTON, m.SourceNPI)
	b = cstr(b, m.Source, 21)
	b = append(b, m.DestTON, m.DestNPI)
	b = cstr(b, m.Dest, 21)
	b = append(b, m.ESM, m.ProtocolID, m.Priority)
	b = cstr(b, m.Schedule, 17)
	b = cstr(b, m.Validity, 17)
	b = append(b, m.RegisteredDelivery, m.Replace, m.DataCoding, m.DefaultMsgID, byte(len(m.Message)))
	b = append(b, m.Message...)
	return appendTLVs(b, m.TLVs), nil
}

/* ---------------------------------------------------------------- decoding */

type reader struct {
	b   []byte
	bad bool
}

func (r *reader) u8() byte {
	if len(r.b) == 0 {
		r.bad = true
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

func (r *reader) str() string {
	i := slices.Index(r.b, 0)
	if i < 0 {
		i = len(r.b)
		r.bad = r.bad || i == 0
	}
	var sb strings.Builder
	for _, c := range r.b[:i] {
		sb.WriteRune(rune(c))
	}
	r.b = r.b[min(i+1, len(r.b)):]
	return sb.String()
}

func (r *reader) take(n int) []byte {
	if n > len(r.b) {
		n, r.bad = len(r.b), true
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) tlvs() []TLV {
	var out []TLV
	for len(r.b) >= 4 {
		t := TLV{Tag: binary.BigEndian.Uint16(r.b)}
		n := int(binary.BigEndian.Uint16(r.b[2:]))
		r.b = r.b[4:]
		t.Value = r.take(n)
		out = append(out, t)
	}
	return out
}

func tlv(l []TLV, tag uint16) ([]byte, bool) {
	for _, t := range l {
		if t.Tag == tag {
			return t.Value, true
		}
	}
	return nil, false
}

func decodeSM(cmd uint32, body []byte) (*SM, error) {
	r := &reader{b: body}
	m := &SM{ServiceType: r.str(), SourceTON: r.u8(), SourceNPI: r.u8(), Source: r.str(), DestTON: r.u8(), DestNPI: r.u8(), Dest: r.str(), ESM: r.u8()}
	if cmd == DataSM {
		m.RegisteredDelivery, m.DataCoding = r.u8(), r.u8()
	} else {
		m.ProtocolID, m.Priority, m.Schedule, m.Validity, m.RegisteredDelivery, m.Replace, m.DataCoding, m.DefaultMsgID = r.u8(), r.u8(), r.str(), r.str(), r.u8(), r.u8(), r.u8(), r.u8()
		m.Message = r.take(int(r.u8()))
	}
	if r.bad {
		return m, errors.New("the PDU is too short")
	}
	m.TLVs = r.tlvs()
	if v, ok := tlv(m.TLVs, tagPayload); ok && len(m.Message) == 0 {
		m.Message = v
	}
	return m, nil
}

type bindInfo struct {
	systemID, password, systemType, addressRange string
	version, ton, npi                            byte
}

func (b *bindInfo) encode() []byte {
	// Longer credentials than the 15 and 8 characters of the standard are common, so they are sent unchanged.
	out := cstr(nil, b.systemID, 0)
	out = cstr(out, b.password, 0)
	out = cstr(out, b.systemType, 13)
	out = append(out, b.version, b.ton, b.npi)
	return cstr(out, b.addressRange, 41)
}

func decodeBind(body []byte) *bindInfo {
	r := &reader{b: body}
	return &bindInfo{systemID: r.str(), password: r.str(), systemType: r.str(), version: r.u8(), ton: r.u8(), npi: r.u8(), addressRange: r.str()}
}

// NamedField is one decoded field for the trace.
type NamedField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func quoted(b []byte) string {
	for _, c := range b {
		if c < 0x20 || c > 0x7E {
			return hex.EncodeToString(b)
		}
	}
	return fmt.Sprintf("%s (%q)", hex.EncodeToString(b), b)
}

// Describe decodes a PDU for people. Passwords are hidden.
func Describe(p *PDU) []NamedField {
	var out []NamedField
	add := func(n string, v any) { out = append(out, NamedField{n, fmt.Sprint(v)}) }
	r := &reader{b: p.Body}
	list := func(l []TLV) {
		for _, t := range l {
			n := tags[t.Tag]
			if n == "" {
				n = "tlv"
			}
			v := quoted(t.Value)
			if t.Tag == tagMessageState && len(t.Value) == 1 {
				v += " " + states[t.Value[0]]
			}
			add(fmt.Sprintf("%s (0x%04X)", n, t.Tag), v)
		}
	}
	switch p.Cmd {
	case BindTransceiver, BindTransmitter, BindReceiver:
		b := decodeBind(p.Body)
		add("system_id", b.systemID)
		add("password", "(hidden)")
		add("system_type", b.systemType)
		add("interface_version", fmt.Sprintf("0x%02X", b.version))
		add("addr_ton / npi", fmt.Sprint(b.ton, " / ", b.npi))
		add("address_range", b.addressRange)
	case BindTransceiver | respBit, BindTransmitter | respBit, BindReceiver | respBit:
		add("system_id", r.str())
		list(r.tlvs())
	case SubmitSM | respBit, DataSM | respBit, DeliverSM | respBit:
		if len(p.Body) > 0 {
			add("message_id", r.str())
			list(r.tlvs())
		}
	case SubmitSM, DeliverSM, DataSM:
		m, err := decodeSM(p.Cmd, p.Body)
		add("service_type", m.ServiceType)
		add("source", fmt.Sprintf("%s (TON %d, NPI %d)", m.Source, m.SourceTON, m.SourceNPI))
		add("destination", fmt.Sprintf("%s (TON %d, NPI %d)", m.Dest, m.DestTON, m.DestNPI))
		add("esm_class", fmt.Sprintf("0x%02X", m.ESM))
		if p.Cmd != DataSM {
			add("protocol_id", m.ProtocolID)
			add("priority_flag", m.Priority)
			add("schedule_delivery_time", m.Schedule)
			add("validity_period", m.Validity)
		}
		add("registered_delivery", m.RegisteredDelivery)
		add("data_coding", fmt.Sprintf("0x%02X", m.DataCoding))
		add("short_message", fmt.Sprintf("%d bytes: %s", len(m.Message), hex.EncodeToString(m.Message)))
		add("text", Decode(m, ""))
		list(m.TLVs)
		if err != nil {
			add("problem", err)
		}
	default:
		if len(p.Body) > 0 {
			add("body", hex.EncodeToString(p.Body))
		}
	}
	return out
}
