import express from 'express';
import http from 'http';
import { Server as SocketServer } from 'socket.io';
import { Server as SsdpServer } from 'node-ssdp';
import path from 'path';
import os from 'os';
import xml2js from 'xml2js';
import { getDescriptionXml, AVTransportXml, ConnectionManagerXml } from './xml';
import { Downloader, DownloadTask } from './downloader';

// Helper to get all active IPv4 interfaces
function getAllIps(): { name: string; address: string }[] {
  const list: { name: string; address: string }[] = [];
  const interfaces = os.networkInterfaces();
  for (const name of Object.keys(interfaces)) {
    for (const net of interfaces[name] || []) {
      if (net.family === 'IPv4' && !net.internal) {
        list.push({ name, address: net.address });
      }
    }
  }
  return list;
}

// Helper to get local IP
function getLocalIp(selectedIp?: string): string {
  const ips = getAllIps();
  
  if (selectedIp) {
    const found = ips.find(item => item.address === selectedIp);
    if (found) return selectedIp;
    console.warn(`[Server] Provided IP ${selectedIp} was not found on active interfaces. Trying to auto-detect...`);
  }

  const priorityIps = ips.filter(item => {
    const name = item.name.toLowerCase();
    const addr = item.address;
    const isVirtual = name.includes('virtual') || name.includes('vbox') || 
                      name.includes('vmware') || name.includes('hyper-v') || 
                      name.includes('wsl') || name.includes('vethernet') || 
                      name.includes('tailscale') || name.includes('zerotier') ||
                      name.includes('loopback') || name.includes('host-only');
    
    const isCommonPrivateRange = addr.startsWith('192.168.') || addr.startsWith('10.');
    const isProxyRange = addr.startsWith('198.18.');
    
    return !isVirtual && !isProxyRange && isCommonPrivateRange;
  });

  if (priorityIps.length > 0 && priorityIps[0]) {
    return priorityIps[0].address;
  }

  const fallbackIps = ips.filter(item => !item.address.startsWith('198.18.'));
  if (fallbackIps.length > 0 && fallbackIps[0]) {
    return fallbackIps[0].address;
  }

  return ips[0]?.address || '127.0.0.1';
}

// Parse arguments
let argIp: string | undefined = undefined;
const args = process.argv.slice(2);
const ipIndex = args.indexOf('--ip');
if (ipIndex !== -1 && args[ipIndex + 1]) {
  argIp = args[ipIndex + 1];
} else if (args[0] && !args[0].startsWith('-')) {
  argIp = args[0];
}

const PORT = 38200;
const IP = getLocalIp(argIp);
const UUID = 'f47ac10b-58cc-4372-a567-0e02b2c3d479'; // Static UUID for testing

console.log('[Server] Active IPv4 interfaces found:');
getAllIps().forEach(item => {
  const activeMark = item.address === IP ? ' *Selected*' : '';
  console.log(`  - ${item.name}: ${item.address}${activeMark}`);
});
console.log(`[Server] To bind a different interface, restart with: npm start -- <IP>`);

const app = express();
const server = http.createServer(app);
const io = new SocketServer(server, {
  cors: {
    origin: '*',
  }
});

// Middleware to parse text/xml body since UPnP control requests are SOAP (XML)
app.use(express.text({ type: ['text/xml', 'application/xml', 'text/plain'] }));

// Serve frontend static files
const publicDir = path.join(__dirname, '../public');
app.use(express.static(publicDir));

const downloadDir = path.join(__dirname, '../downloads');
app.use('/media', express.static(downloadDir));

// Keep track of current media rendering states
let currentMedia = {
  uri: '',
  title: 'No media loaded',
  state: 'STOPPED'
};

// Initialize Downloader
const downloader = new Downloader(downloadDir, (tasks) => {
  // Broadcast updated tasks to clients
  io.emit('tasks', tasks);
});

// DLNA XML descriptions routing
app.get('/description.xml', (req, res) => {
  res.type('text/xml');
  res.send(getDescriptionXml(IP, PORT, UUID));
});

app.get('/xml/AVTransport.xml', (req, res) => {
  res.type('text/xml');
  res.send(AVTransportXml);
});

app.get('/xml/ConnectionManager.xml', (req, res) => {
  res.type('text/xml');
  res.send(ConnectionManagerXml);
});

// Fake empty 1x1 png for icon
app.get('/icon.png', (req, res) => {
  const img = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=', 'base64');
  res.writeHead(200, {
    'Content-Type': 'image/png',
    'Content-Length': img.length
  });
  res.end(img);
});

// UPnP Control Endpoint for ConnectionManager
app.post('/upnp/control/ConnectionManager', (req, res) => {
  const rawSoapAction = req.headers.soapaction || '';
  const soapAction = (Array.isArray(rawSoapAction) ? rawSoapAction[0] : rawSoapAction) || '';
  console.log(`[UPnP] ConnectionManager Action: ${soapAction}`);
  
  let xmlResponse = '';
  if (soapAction.includes('GetProtocolInfo')) {
    xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetProtocolInfoResponse xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1">
      <Source></Source>
      <Sink>http-get:*:audio/mpeg:*,http-get:*:audio/mp4:*,http-get:*:audio/x-ms-wma:*,http-get:*:audio/wav:*,http-get:*:audio/ogg:*,http-get:*:audio/flac:*,http-get:*:video/mp4:*,http-get:*:video/x-msvideo:*,http-get:*:video/x-matroska:*,http-get:*:video/quicktime:*</Sink>
    </u:GetProtocolInfoResponse>
  </s:Body>
</s:Envelope>`;
  } else if (soapAction.includes('GetCurrentConnectionIDs')) {
    xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetCurrentConnectionIDsResponse xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1">
      <ConnectionIDs>0</ConnectionIDs>
    </u:GetCurrentConnectionIDsResponse>
  </s:Body>
</s:Envelope>`;
  } else {
    xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>401</errorCode>
          <errorDescription>Invalid Action</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`;
  }
  res.type('text/xml; charset="utf-8"');
  res.set('EXT', '');
  res.send(xmlResponse);
});

// Helper to extract metadata details from DIDL XML
async function parseMetadata(metadataXml: string): Promise<{ title: string; creator?: string }> {
  if (!metadataXml || metadataXml.trim() === '') {
    return { title: 'Unknown Media' };
  }
  try {
    const parser = new xml2js.Parser({ explicitArray: false, ignoreAttrs: true });
    const result = await parser.parseStringPromise(metadataXml);
    
    // Look for DIDL-Lite structure
    const item = result?.['DIDL-Lite']?.item || result?.item;
    if (item) {
      const title = item['dc:title'] || item['title'] || 'Unknown Media';
      const creator = item['dc:creator'] || item['creator'];
      return { title, creator };
    }
  } catch (e: any) {
    console.error('[Metadata Parser] Error parsing DIDL-Lite metadata:', e.message);
  }
  return { title: 'Unknown Media' };
}

// UPnP Control Endpoint for AVTransport
app.post('/upnp/control/AVTransport', async (req, res) => {
  const rawSoapAction = req.headers.soapaction || '';
  const soapAction = (Array.isArray(rawSoapAction) ? rawSoapAction[0] : rawSoapAction) || '';
  const bodyXml = req.body;
  if (!soapAction.includes('GetPositionInfo') && !soapAction.includes('GetTransportInfo')) {
    console.log(`[UPnP] AVTransport Action: ${soapAction}`);
  }

  let xmlResponse = '';

  try {
    const parser = new xml2js.Parser({ explicitArray: false });
    const parsedBody = await parser.parseStringPromise(bodyXml);
    const envelope = parsedBody['s:Envelope'] || parsedBody['SOAP-ENV:Envelope'];
    const body = envelope['s:Body'] || envelope['SOAP-ENV:Body'];

    if (soapAction.includes('SetAVTransportURI')) {
      const actionNode = body['u:SetAVTransportURI'] || body['SetAVTransportURI'];
      const uri = actionNode['CurrentURI'];
      const metadataXml = actionNode['CurrentURIMetaData'];

      const metadata = await parseMetadata(metadataXml);
      console.log(`[UPnP] Push Request! URL: ${uri}`);
      console.log(`[UPnP] Push Metadata : ${JSON.stringify(metadata)}`);

      currentMedia.uri = uri;
      currentMedia.title = metadata.title;
      currentMedia.state = 'STOPPED';

      // Start downloading in downloader
      let extension = path.extname(new URL(uri).pathname) || '';
      // If extension is empty, check if we can guess it or use common format
      let filename = metadata.title;
      if (extension && !filename.endsWith(extension)) {
        filename += extension;
      } else if (!extension) {
        // Default to mp4 if no extension is found
        filename += '.mp4';
      }

      downloader.addTask(uri, filename, metadata.creator);

      io.emit('push-received', {
        url: uri,
        title: metadata.title,
        timestamp: new Date().toISOString()
      });

      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetAVTransportURIResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
    } else if (soapAction.includes('Play')) {
      currentMedia.state = 'PLAYING';
      io.emit('media-state', currentMedia);

      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
    } else if (soapAction.includes('Stop')) {
      currentMedia.state = 'STOPPED';
      io.emit('media-state', currentMedia);

      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:StopResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
    } else if (soapAction.includes('Pause')) {
      currentMedia.state = 'PAUSED_PLAYBACK';
      io.emit('media-state', currentMedia);

      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PauseResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
    } else if (soapAction.includes('GetTransportInfo')) {
      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <CurrentTransportState>${currentMedia.state}</CurrentTransportState>
      <CurrentTransportStatus>OK</CurrentTransportStatus>
      <CurrentSpeed>1</CurrentSpeed>
    </u:GetTransportInfoResponse>
  </s:Body>
</s:Envelope>`;
    } else if (soapAction.includes('GetPositionInfo')) {
      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <Track>1</Track>
      <TrackDuration>00:00:00</TrackDuration>
      <TrackMetaData></TrackMetaData>
      <TrackURI>${currentMedia.uri}</TrackURI>
      <RelTime>00:00:00</RelTime>
      <AbsTime>00:00:00</AbsTime>
      <RelCount>0</RelCount>
      <AbsCount>0</AbsCount>
    </u:GetPositionInfoResponse>
  </s:Body>
</s:Envelope>`;
    } else {
      // Generic OK response for actions we don't implement specifically (e.g. GetDeviceCapabilities)
      const actionName = soapAction.split('#')[1] || 'UnknownAction';
      xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:${actionName}Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
    }
  } catch (err: any) {
    console.error('[UPnP] Error handling AVTransport soap request:', err.message);
    xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>501</errorCode>
          <errorDescription>Action Failed</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`;
  }

  res.type('text/xml; charset="utf-8"');
  res.set('EXT', '');
  res.send(xmlResponse);
});

// Socket.io Connection
io.on('connection', (socket) => {
  console.log('[Socket] Client connected');
  // Send current tasks immediately
  socket.emit('tasks', downloader.getTasks());
  socket.emit('media-state', currentMedia);

  socket.on('clear-queue', () => {
    downloader.clearQueue();
  });

  socket.on('pause-task', (id) => {
    downloader.pauseTask(id);
  });

  socket.on('resume-task', (id) => {
    downloader.resumeTask(id);
  });

  socket.on('remove-task', (id) => {
    downloader.removeTask(id);
  });

  socket.on('disconnect', () => {
    console.log('[Socket] Client disconnected');
  });
});

// Start HTTP Server
server.listen(PORT, '0.0.0.0', () => {
  console.log(`[HTTP Server] DLNA Service is running on http://${IP}:${PORT}/description.xml`);
  console.log(`[HTTP Server] Test Frontend is running on http://${IP}:${PORT}`);
  
  // Start SSDP Server (Broadcasting)
  const ssdpServer = new SsdpServer({
    location: `http://${IP}:${PORT}/description.xml`,
    udn: `uuid:${UUID}`,
    allowWildcards: true,
    ssdpSig: 'OS/Windows/10.0 UPnP/1.0 DLNADOC/1.50'
  });

  ssdpServer.addUSN('upnp:rootdevice');
  ssdpServer.addUSN('urn:schemas-upnp-org:device:MediaRenderer:1');
  ssdpServer.addUSN('urn:schemas-upnp-org:service:AVTransport:1');
  ssdpServer.addUSN('urn:schemas-upnp-org:service:ConnectionManager:1');

  try {
    ssdpServer.start();
    console.log('[SSDP Server] SSDP broadcast started successfully.');
  } catch (err: any) {
    console.error(`[SSDP Server] Failed to start SSDP broadcast: ${err.message}`);
    console.error(`[SSDP Server] Note: This is usually because Windows 'SSDP Discovery' service is running and occupying port 1900.`);
    console.error(`[SSDP Server] You can stop it by running 'net stop SSDPSRV' in Administrator Command Prompt.`);
    console.error(`[SSDP Server] Even without SSDP broadcast, you can still test pushing using the 'test-push.js' script.`);
  }

  // Clean shutdown
  process.on('SIGINT', () => {
    console.log('\n[Server] Shutting down SSDP and HTTP servers...');
    ssdpServer.stop();
    server.close(() => {
      console.log('[Server] Server stopped. Goodbye!');
      process.exit(0);
    });
  });
});
