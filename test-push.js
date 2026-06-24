const http = require('http');

function sendPush(uri, title, creator) {
  return new Promise((resolve, reject) => {
    const soapBody = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <InstanceID>0</InstanceID>
      <CurrentURI>${uri}</CurrentURI>
      <CurrentURIMetaData>&lt;DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"&gt;&lt;item id="0" parentID="-1" restricted="1"&gt;&lt;dc:title&gt;${title}&lt;/dc:title&gt;&lt;dc:creator&gt;${creator}&lt;/dc:creator&gt;&lt;upnp:class&gt;object.item.audioItem.musicTrack&lt;/upnp:class&gt;&lt;/item&gt;&lt;/DIDL-Lite&gt;</CurrentURIMetaData>
    </u:SetAVTransportURI>
  </s:Body>
</s:Envelope>`;

    const req = http.request({
      hostname: '127.0.0.1',
      port: 38200,
      path: '/upnp/control/AVTransport',
      method: 'POST',
      headers: {
        'Content-Type': 'text/xml; charset="utf-8"',
        'SOAPACTION': '"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"',
        'Content-Length': Buffer.byteLength(soapBody)
      }
    }, (res) => {
      let data = '';
      res.on('data', chunk => { data += chunk; });
      res.on('end', () => {
        console.log(`[Test Client] Push Response: ${title} (${creator}) - Status: ${res.statusCode}`);
        resolve();
      });
    });

    req.on('error', (e) => {
      console.error(`[Test Client] Error: ${e.message}`);
      reject(e);
    });

    req.write(soapBody);
    req.end();
  });
}

async function runTests() {
  const testAudioUrl = 'https://www.w3schools.com/html/horse.mp3';
  const title = '同名歌手去重测试';

  console.log('\n--- 1. Push: new track "歌手A" (Should download) ---');
  await sendPush(testAudioUrl + '?t=dedup1', title, '歌手A');
  await new Promise(r => setTimeout(r, 4000)); // wait download

  console.log('\n--- 2. Push: same track "歌手A" again (Should SKIP download) ---');
  await sendPush(testAudioUrl + '?t=dedup2', title, '歌手A');
  await new Promise(r => setTimeout(r, 2000));

  console.log('\n--- 3. Push: same name but "歌手B" (Should DOWNLOAD under renamed "歌手B - ...") ---');
  await sendPush(testAudioUrl + '?t=dedup3', title, '歌手B');
  await new Promise(r => setTimeout(r, 4000));
}

runTests().catch(console.error);
