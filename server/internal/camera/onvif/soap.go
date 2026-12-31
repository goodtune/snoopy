package onvif

import (
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
)

// XML namespaces of the services and their messages.
const (
	nsDevice = "http://www.onvif.org/ver10/device/wsdl"
	nsMedia  = "http://www.onvif.org/ver10/media/wsdl"
	nsEvents = "http://www.onvif.org/ver10/events/wsdl"
	nsWSNT   = "http://docs.oasis-open.org/wsn/b-2"
)

// node is a parsed XML element.
type node struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Nodes   []node     `xml:",any"`
	Text    string     `xml:",chardata"`
}

// at returns the element at a path of local names (nil if absent).
func (n *node) at(path ...string) *node {
	for _, p := range path {
		if n == nil {
			return nil
		}
		var next *node
		for i := range n.Nodes {
			if n.Nodes[i].XMLName.Local == p {
				next = &n.Nodes[i]
				break
			}
		}
		n = next
	}
	return n
}

// text returns the trimmed text at path, "" if absent.
func (n *node) text(path ...string) string {
	if n = n.at(path...); n == nil {
		return ""
	}
	return strings.TrimSpace(n.Text)
}

func (n *node) attr(name string) string {
	if n != nil {
		for _, a := range n.Attrs {
			if a.Name.Local == name {
				return a.Value
			}
		}
	}
	return ""
}

// fault is a SOAP fault.
type fault struct {
	status    int
	code      string // env:Sender or env:Receiver
	subcodes  []string
	reason    string
	challenge bool // ask for HTTP Digest
}

func (f *fault) Error() string { return f.reason }

func badRequest(reason string, subcodes ...string) *fault {
	return &fault{status: http.StatusBadRequest, code: "env:Sender", subcodes: subcodes, reason: reason}
}

func unsupported(op string) *fault {
	return &fault{status: http.StatusInternalServerError, code: "env:Receiver", subcodes: []string{"ter:ActionNotSupported"}, reason: op + " is not supported"}
}

func (f *fault) body() string {
	sub := ""
	for i := len(f.subcodes) - 1; i >= 0; i-- {
		sub = "<env:Subcode><env:Value>" + f.subcodes[i] + "</env:Value>" + sub + "</env:Subcode>"
	}
	return "<env:Fault><env:Code><env:Value>" + f.code + "</env:Value>" + sub + "</env:Code>" +
		`<env:Reason><env:Text xml:lang="en">` + esc(f.reason) + "</env:Text></env:Reason></env:Fault>"
}

func esc(s string) string { return html.EscapeString(s) }

const envelopeOpen = `<?xml version="1.0" encoding="UTF-8"?>` +
	`<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope"` +
	` xmlns:wsa="http://www.w3.org/2005/08/addressing"` +
	` xmlns:wsnt="http://docs.oasis-open.org/wsn/b-2"` +
	` xmlns:wstop="http://docs.oasis-open.org/wsn/t-1"` +
	` xmlns:tds="http://www.onvif.org/ver10/device/wsdl"` +
	` xmlns:trt="http://www.onvif.org/ver10/media/wsdl"` +
	` xmlns:tev="http://www.onvif.org/ver10/events/wsdl"` +
	` xmlns:tt="http://www.onvif.org/ver10/schema"` +
	` xmlns:tns1="http://www.onvif.org/ver10/topics"` +
	` xmlns:ter="http://www.onvif.org/ver10/error"` +
	` xmlns:xs="http://www.w3.org/2001/XMLSchema">`

func writeEnvelope(w http.ResponseWriter, status int, action, relatesTo, body string) {
	var b strings.Builder
	b.WriteString(envelopeOpen)
	if action != "" {
		b.WriteString("<env:Header><wsa:Action>" + esc(action) + "</wsa:Action>")
		if relatesTo != "" {
			b.WriteString("<wsa:RelatesTo>" + esc(relatesTo) + "</wsa:RelatesTo>")
		}
		b.WriteString("</env:Header>")
	}
	b.WriteString("<env:Body>" + body + "</env:Body></env:Envelope>")
	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, b.String())
}

const maxRequestBytes = 64 << 10

// readEnvelope parses a request into its header and operation.
func readEnvelope(r io.Reader) (header, op *node, err error) {
	var env node
	d := xml.NewDecoder(io.LimitReader(r, maxRequestBytes))
	if err := d.Decode(&env); err != nil {
		return nil, nil, badRequest("not well-formed XML", "ter:WellFormed")
	}
	body := env.at("Body")
	if env.XMLName.Local != "Envelope" || body == nil || len(body.Nodes) == 0 {
		return nil, nil, badRequest("not a SOAP request", "ter:WellFormed")
	}
	return env.at("Header"), &body.Nodes[0], nil
}

func elem(name string, v any) string {
	return fmt.Sprintf("<%s>%s</%s>", name, esc(fmt.Sprint(v)), name)
}
