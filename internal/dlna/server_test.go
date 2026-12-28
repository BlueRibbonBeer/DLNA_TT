package dlna

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dlna_tt/internal/downloader"
)

func TestSOAPControlAndPositionInfoEscaping(t *testing.T) {
	dl := downloader.New(t.TempDir(), nil)
	srv := NewServer("127.0.0.1", "My Custom DLNA", "11111111-2222-4333-8444-555555555555", dl, nil)

	mux := http.NewServeMux()
	mux.HandleFunc("/description.xml", srv.handleDescription)
	mux.HandleFunc("/upnp/control/AVTransport", srv.handleAVTransport)
	mux.HandleFunc("/upnp/control/RenderingControl", srv.handleRenderingControl)

	// 0. Check custom friendlyName and RenderingControl in description.xml
	descReq := httptest.NewRequest(http.MethodGet, "/description.xml", nil)
	descRec := httptest.NewRecorder()
	mux.ServeHTTP(descRec, descReq)
	if !strings.Contains(descRec.Body.String(), "<friendlyName>My Custom DLNA</friendlyName>") {
		t.Fatalf("description.xml missing custom friendlyName")
	}
	if !strings.Contains(descRec.Body.String(), "RenderingControl:1") {
		t.Fatalf("description.xml missing RenderingControl service")
	}

	// 1. SetAVTransportURI with '&' in URL and DIDL-Lite metadata
	soapSet := `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <InstanceID>0</InstanceID>
      <CurrentURI>http://example.com/a.mp3?x=1&amp;y=2</CurrentURI>
      <CurrentURIMetaData>&lt;DIDL-Lite&gt;&lt;item&gt;&lt;dc:title&gt;Song A&lt;/dc:title&gt;&lt;/item&gt;&lt;/DIDL-Lite&gt;</CurrentURIMetaData>
    </u:SetAVTransportURI>
  </s:Body>
</s:Envelope>`
	req := httptest.NewRequest(http.MethodPost, "/upnp/control/AVTransport", strings.NewReader(soapSet))
	req.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"`)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("SetAVTransportURI status = %d, want 200", rec.Code)
	}

	// 2. SetNextAVTransportURI
	soapNext := `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:SetNextAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <InstanceID>0</InstanceID>
      <NextURI>http://example.com/b.mp3?k=1&amp;v=2</NextURI>
      <NextURIMetaData>&lt;DIDL-Lite&gt;&lt;item&gt;&lt;dc:title&gt;Song B&lt;/dc:title&gt;&lt;/item&gt;&lt;/DIDL-Lite&gt;</NextURIMetaData>
    </u:SetNextAVTransportURI>
  </s:Body>
</s:Envelope>`
	req2 := httptest.NewRequest(http.MethodPost, "/upnp/control/AVTransport", strings.NewReader(soapNext))
	req2.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#SetNextAVTransportURI"`)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("SetNextAVTransportURI status = %d, want 200", rec2.Code)
	}

	// 3. GetPositionInfo must produce valid XML with escaped TrackURI & TrackMetaData
	soapPos := `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetPositionInfo xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:GetPositionInfo></s:Body></s:Envelope>`
	req3 := httptest.NewRequest(http.MethodPost, "/upnp/control/AVTransport", strings.NewReader(soapPos))
	req3.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#GetPositionInfo"`)
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("GetPositionInfo status = %d, want 200", rec3.Code)
	}
	var dummy interface{}
	if err := xml.NewDecoder(bytes.NewReader(rec3.Body.Bytes())).Decode(&dummy); err != nil {
		t.Fatalf("GetPositionInfo returned invalid XML: %v", err)
	}
	fields := extractSOAPFields(rec3.Body.Bytes())
	if fields["TrackURI"] != "http://example.com/a.mp3?x=1&y=2" {
		t.Fatalf("TrackURI = %q, want http://example.com/a.mp3?x=1&y=2", fields["TrackURI"])
	}
	if !strings.Contains(fields["TrackMetaData"], "Song A") {
		t.Fatalf("TrackMetaData = %q, expected Song A", fields["TrackMetaData"])
	}

	// 4. Next switches to Song B
	soapDoNext := `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:Next xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:Next></s:Body></s:Envelope>`
	req4 := httptest.NewRequest(http.MethodPost, "/upnp/control/AVTransport", strings.NewReader(soapDoNext))
	req4.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#Next"`)
	rec4 := httptest.NewRecorder()
	mux.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("Next status = %d, want 200", rec4.Code)
	}
	if got := srv.GetMediaState().URI; got != "http://example.com/b.mp3?k=1&v=2" {
		t.Fatalf("After Next URI = %q, want http://example.com/b.mp3?k=1&v=2", got)
	}

	// 5. RenderingControl SetVolume / GetVolume / SetMute / GetMute
	soapSetVol := `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:SetVolume xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1"><InstanceID>0</InstanceID><Channel>Master</Channel><DesiredVolume>42</DesiredVolume></u:SetVolume></s:Body></s:Envelope>`
	req5 := httptest.NewRequest(http.MethodPost, "/upnp/control/RenderingControl", strings.NewReader(soapSetVol))
	req5.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:RenderingControl:1#SetVolume"`)
	rec5 := httptest.NewRecorder()
	mux.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusOK {
		t.Fatalf("SetVolume status = %d, want 200", rec5.Code)
	}
	vol, muted := srv.GetVolume()
	if vol != 42 || muted {
		t.Fatalf("GetVolume = (%d, %v), want (42, false)", vol, muted)
	}
}
