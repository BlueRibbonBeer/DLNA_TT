import express from 'express';
import http from 'http';
import {Server as SocketServer} from 'socket.io';
import {Server as SsdpServer} from 'node-ssdp';
import path from 'path';
import os from 'os';
import xml2js from 'xml2js';
import axios from 'axios';
import {getDescriptionXml, AVTransportXml, ConnectionManagerXml} from './xml';
import {Downloader} from './downloader';

// Helper to get all active IPv4 interfaces
function getAllIps(): { name: string; address: string }[] {
    const list: { name: string; address: string }[] = [];
    const interfaces = os.networkInterfaces();
    for (const name of Object.keys(interfaces)) {
        for (const net of interfaces[name] || []) {
            if (net.family === 'IPv4' && !net.internal) {
                list.push({name, address: net.address});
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
app.use(express.text({type: ['text/xml', 'application/xml', 'text/plain']}));

// Serve frontend static files
const publicDir = path.join(__dirname, '../public');
app.use(express.static(publicDir));

const downloadDir = path.join(__dirname, '../downloads');
app.use('/media', express.static(downloadDir));

function parseTimeToSeconds(timeStr: string): number {
    if (!timeStr) return 0;
    timeStr = timeStr.trim();

    if (timeStr.includes(':')) {
        const parts = timeStr.split(':');
        if (parts.length === 3) {
            const h = parseFloat(parts[0] || '0');
            const m = parseFloat(parts[1] || '0');
            const s = parseFloat(parts[2] || '0');
            return h * 3600 + m * 60 + s;
        } else if (parts.length === 2) {
            const m = parseFloat(parts[0] || '0');
            const s = parseFloat(parts[1] || '0');
            return m * 60 + s;
        }
    }

    const num = parseFloat(timeStr);
    if (!isNaN(num)) {
        if (num > 10000) {
            return num / 1000;
        }
        return num;
    }

    return 0;
}

function formatSecondsToTime(seconds: number): string {
    if (isNaN(seconds) || seconds < 0) return '00:00:00';
    const h = Math.floor(seconds / 3600);
    const m = Math.floor((seconds % 3600) / 60);
    const s = Math.floor(seconds % 60);
    const pad = (n: number) => String(n).padStart(2, '0');
    return `${pad(h)}:${pad(m)}:${pad(s)}`;
}

function escapeXml(unsafe: string): string {
    return unsafe
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&apos;');
}

// Keep track of current media rendering states
let currentMedia = {
    uri: '',
    title: 'No media loaded',
    state: 'STOPPED',
    metadata: ''
};

let playerProgress = {
    currentTime: 0,
    duration: 0
};

// DLNA Eventing (GENA SUBSCRIBE) tracking
interface DLNASubscription {
    sid: string;
    callbackUrl: string;
    seq: number;
    timeout: number;
}

let subscriptions = new Map<string, DLNASubscription>();

// Initialize Downloader
const downloader = new Downloader(downloadDir, (tasks) => {
    io.emit('tasks', tasks);
});

// Helper to broadcast NOTIFY LastChange to all subscribed phones
async function notifySubscribers() {
    if (subscriptions.size === 0) return;

    const escapedMetadata = escapeXml(currentMedia.metadata || '');

    const relTime = formatSecondsToTime(playerProgress.currentTime);
    const duration = formatSecondsToTime(playerProgress.duration);

    // XML body for NOTIFY
    const notifyBody = `<?xml version="1.0" encoding="utf-8"?>
<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">
  <e:property>
    <LastChange>&lt;Event xmlns=&quot;urn:schemas-upnp-org:metadata-1-0/AVT/&quot;&gt;
  &lt;InstanceID val=&quot;0&quot;&gt;
    &lt;TransportState val=&quot;${currentMedia.state}&quot;/&gt;
    &lt;AVTransportURI val=&quot;${currentMedia.uri}&quot;/&gt;
    &lt;AVTransportURIMetaData val=&quot;${escapedMetadata}&quot;/&gt;
    &lt;CurrentTrackURI val=&quot;${currentMedia.uri}&quot;/&gt;
    &lt;CurrentTrackDuration val=&quot;${duration}&quot;/&gt;
    &lt;RelativeTimePosition val=&quot;${relTime}&quot;/&gt;
    &lt;AbsoluteTimePosition val=&quot;${relTime}&quot;/&gt;
  &lt;/InstanceID&gt;
&lt;/Event&gt;</LastChange>
  </e:property>
</e:propertyset>`;

    for (const [sid, sub] of subscriptions.entries()) {
        try {
            // Callback can contain multiple URLs, take the first one
            const url = sub.callbackUrl.replace(/[<>]/g, '').split(',')[0]?.trim();
            if (!url) continue;

            await axios.post(url, notifyBody, {
                headers: {
                    'CONTENT-TYPE': 'text/xml; charset="utf-8"',
                    'NT': 'upnp:event',
                    'NTS': 'upnp:propchange',
                    'SID': sid,
                    'SEQ': String(sub.seq++)
                },
                timeout: 2000
            });
        } catch (e: any) {
            // If subscriber is offline or connection failed, remove it
            console.log(`[DLNA Eventing] Failed to notify subscriber ${sid}. Removing.`);
            subscriptions.delete(sid);
        }
    }
}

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

// UPnP Event Subscription Routing (GENA SUBSCRIBE)
app.all('/upnp/event/AVTransport', (req, res) => {
    const method = req.method.toUpperCase();

    if (method === 'SUBSCRIBE') {
        const callback = req.headers.callback as string || '';
        const nt = req.headers.nt as string || '';
        let sid = req.headers.sid as string || '';

        // If new subscription
        if (!sid && callback) {
            sid = `uuid:${Math.random().toString(36).substring(2, 15)}-${Math.random().toString(36).substring(2, 15)}`;
            subscriptions.set(sid, {
                sid,
                callbackUrl: callback,
                seq: 0,
                timeout: 1800
            });
            console.log(`[DLNA Eventing] New Subscription: ${sid} -> ${callback}`);
        } else if (sid) {
            // Subscription Renewal
            const sub = subscriptions.get(sid);
            if (sub) {
                sub.seq = 0; // Reset seq
                console.log(`[DLNA Eventing] Subscription Renewed: ${sid}`);
            } else {
                res.status(412).send('Precondition Failed');
                return;
            }
        } else {
            res.status(400).send('Bad Request');
            return;
        }

        res.set({
            'SERVER': 'OS/Windows/10.0 UPnP/1.0 DLNADOC/1.50',
            'SID': sid,
            'TIMEOUT': 'Second-1800'
        });
        res.status(200).end();

        // Trigger initial notification
        setTimeout(() => notifySubscribers(), 100);

    } else if (method === 'UNSUBSCRIBE') {
        const sid = req.headers.sid as string || '';
        if (sid && subscriptions.has(sid)) {
            subscriptions.delete(sid);
            console.log(`[DLNA Eventing] Unsubscription: ${sid}`);
            res.status(200).end();
        } else {
            res.status(412).send('Precondition Failed');
        }
    } else {
        res.status(405).send('Method Not Allowed');
    }
});

// UPnP Control Endpoint for ConnectionManager
app.post('/upnp/control/ConnectionManager', (req, res) => {
    const rawSoapAction = req.headers.soapaction || '';
    const soapAction = (Array.isArray(rawSoapAction) ? rawSoapAction[0] : rawSoapAction) || '';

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
        return {title: 'Unknown Media'};
    }
    try {
        const parser = new xml2js.Parser({explicitArray: false, ignoreAttrs: true});
        const result = await parser.parseStringPromise(metadataXml);
        const item = result?.['DIDL-Lite']?.item || result?.item;
        if (item) {
            const title = item['dc:title'] || item['title'] || 'Unknown Media';
            const creator = item['dc:creator'] || item['creator'];
            return {title, creator};
        }
    } catch (e: any) {
        console.error('[Metadata Parser] Error parsing DIDL-Lite metadata:', e.message);
    }
    return {title: 'Unknown Media'};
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
        const parser = new xml2js.Parser({explicitArray: false});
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
            currentMedia.metadata = metadataXml;

            // Start downloading in downloader
            let extension = path.extname(new URL(uri).pathname) || '';
            let filename = metadata.title;
            if (extension && !filename.endsWith(extension)) {
                filename += extension;
            } else if (!extension) {
                filename += '.mp4';
            }

            downloader.addTask(uri, filename, metadata.creator);

            io.emit('push-received', {
                url: uri,
                title: metadata.title,
                timestamp: new Date().toISOString()
            });

            // Notify web player to change media / track
            io.emit('play-now', {
                url: uri,
                title: metadata.title
            });

            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetAVTransportURIResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Play')) {
            currentMedia.state = 'PLAYING';
            io.emit('media-state', currentMedia);
            io.emit('dlna-play');
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Stop')) {
            currentMedia.state = 'STOPPED';
            io.emit('media-state', currentMedia);
            io.emit('dlna-stop');
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:StopResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Pause')) {
            currentMedia.state = 'PAUSED_PLAYBACK';
            io.emit('media-state', currentMedia);
            io.emit('dlna-pause');
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PauseResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Seek')) {
            const actionNode = body['u:Seek'] || body['Seek'];
            const target = actionNode['Target'];
            const seconds = parseTimeToSeconds(target);
            console.log(`[UPnP] Seek requested to: ${target} (${seconds}s)`);

            io.emit('dlna-seek', seconds);

            // Update local cache
            playerProgress.currentTime = seconds;
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SeekResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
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
            const relTime = formatSecondsToTime(playerProgress.currentTime);
            const duration = formatSecondsToTime(playerProgress.duration);
            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <Track>1</Track>
      <TrackDuration>${duration}</TrackDuration>
      <TrackMetaData>${currentMedia.metadata || ''}</TrackMetaData>
      <TrackURI>${currentMedia.uri}</TrackURI>
      <RelTime>${relTime}</RelTime>
      <AbsTime>${relTime}</AbsTime>
      <RelCount>0</RelCount>
      <AbsCount>0</AbsCount>
    </u:GetPositionInfoResponse>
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
    socket.emit('tasks', downloader.getTasks());
    socket.emit('media-state', currentMedia);

    socket.on('clear-queue', () => {
        downloader.clearQueue();
    });

    socket.on('play-progress', (progress: { currentTime?: number; duration?: number }) => {
        if (progress) {
            const oldTime = playerProgress.currentTime;
            playerProgress.currentTime = progress.currentTime || 0;
            playerProgress.duration = progress.duration || 0;

            // If time change is significant, seek happened in browser. Broadcast notification!
            if (Math.abs(playerProgress.currentTime - oldTime) > 3) {
                notifySubscribers();
            }
        }
    });

    socket.on('player-state-change', (state: string) => {
        if (currentMedia.state !== state) {
            currentMedia.state = state;
            console.log(`[Web Player Sync] Web player changed state to: ${state}`);
            io.emit('media-state', currentMedia);
            notifySubscribers();
        }
    });

    socket.on('player-media-change', (data: { uri: string; title: string }) => {
        if (data) {
            currentMedia.uri = data.uri;
            currentMedia.title = data.title;
            io.emit('media-state', currentMedia);
            console.log(`[Web Player Sync] Web player changed media to: ${data.title} (${data.uri})`);
            notifySubscribers();
        }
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

    process.on('SIGINT', () => {
        console.log('\n[Server] Shutting down SSDP and HTTP servers...');
        ssdpServer.stop();
        server.close(() => {
            console.log('[Server] Server stopped. Goodbye!');
            process.exit(0);
        });
    });
});
