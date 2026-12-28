import fs from 'fs';
import path from 'path';
import axios from 'axios';
import NodeID3 from 'node-id3';

export interface DownloadTask {
    id: string;
    url: string;
    filename: string;
    creator?: string | undefined;
    status: 'pending' | 'downloading' | 'completed' | 'failed' | 'paused';
    progress: number;
    totalBytes: number;
    downloadedBytes: number;
    error?: string;
    addedAt: string;
}

interface ActiveController {
    abortController: AbortController;
    writer: fs.WriteStream;
}

export class Downloader {
    private queue: DownloadTask[] = [];
    private downloadDir: string;
    private onStatusChange: (tasks: DownloadTask[]) => void;
    private MAX_CONCURRENT = 5;

    // Track active downloads by task ID
    private activeControllers = new Map<string, ActiveController>();

    constructor(downloadDir: string, onStatusChange: (tasks: DownloadTask[]) => void) {
        this.downloadDir = downloadDir;
        this.onStatusChange = onStatusChange;

        if (!fs.existsSync(this.downloadDir)) {
            fs.mkdirSync(this.downloadDir, {recursive: true});
        }
    }

    public getDownloadDir(): string {
        return this.downloadDir;
    }

    public setDownloadDir(newDir: string): void {
        const resolved = path.resolve(newDir);
        if (!fs.existsSync(resolved)) {
            fs.mkdirSync(resolved, {recursive: true});
        }
        this.downloadDir = resolved;
        console.log(`[Downloader] Download directory updated to: ${this.downloadDir}`);
    }

    public addTask(url: string, filename: string, creator?: string): void {
        const existing = this.queue.find(t => t.url === url);
        if (existing) {
            console.log(`[Downloader] URL already in queue: ${url}`);
            return;
        }

        let cleanFilename = filename.replace(/[\\/:*?"<>|]/g, '_').trim();
        if (!cleanFilename) {
            const urlPath = new URL(url).pathname;
            const ext = path.extname(urlPath) || '.media';
            cleanFilename = `media_${Date.now()}${ext}`;
        }

        let filePath = path.join(this.downloadDir, cleanFilename);
        let shouldSkip = false;
        let localSize = 0;

        // Check if file already exists locally
        if (fs.existsSync(filePath)) {
            try {
                const stats = fs.statSync(filePath);
                if (stats.size > 0) {
                    localSize = stats.size;
                    // If it is an MP3, check ID3 artist tag
                    if (cleanFilename.toLowerCase().endsWith('.mp3')) {
                        const tags = NodeID3.read(filePath);
                        const localArtist = tags.artist ? String(tags.artist).trim() : '';
                        const targetArtist = creator ? String(creator).trim() : '';

                        if (localArtist === targetArtist) {
                            shouldSkip = true;
                        } else {
                            console.log(`[Downloader] File "${cleanFilename}" exists but artist differs (Local: "${localArtist}", Target: "${targetArtist}").`);
                            // Rename new file to include creator prefix to avoid overwriting the existing one
                            const prefix = targetArtist ? `${targetArtist} - ` : 'new_';
                            cleanFilename = `${prefix}${cleanFilename}`;
                            filePath = path.join(this.downloadDir, cleanFilename);

                            // Double check if the renamed file already exists and matches
                            if (fs.existsSync(filePath)) {
                                const renamedStats = fs.statSync(filePath);
                                if (renamedStats.size > 0) {
                                    const renamedTags = NodeID3.read(filePath);
                                    const renamedLocalArtist = renamedTags.artist ? String(renamedTags.artist).trim() : '';
                                    if (renamedLocalArtist === targetArtist) {
                                        shouldSkip = true;
                                        localSize = renamedStats.size;
                                    }
                                }
                            }
                        }
                    } else {
                        // Non-MP3 files, filename match is enough
                        shouldSkip = true;
                    }
                }
            } catch (e) {
                // Proceed with download if stats/ID3 check fails
            }
        }

        const task: DownloadTask = {
            id: Math.random().toString(36).substring(2, 9),
            url,
            filename: cleanFilename,
            creator,
            status: shouldSkip ? 'completed' : 'pending',
            progress: shouldSkip ? 100 : 0,
            totalBytes: shouldSkip ? localSize : 0,
            downloadedBytes: shouldSkip ? localSize : 0,
            addedAt: new Date().toISOString()
        };

        if (shouldSkip) {
            console.log(`[Downloader] File "${cleanFilename}" already exists locally with matching artist. Skipping download.`);
        }

        this.queue.push(task);
        console.log(`[Downloader] Added task: ${cleanFilename} (${url})`);
        this.notify();

        if (task.status === 'pending') {
            this.processQueue();
        }
    }

    public getTasks(): DownloadTask[] {
        return this.queue;
    }

    public clearQueue(): void {
        // Keep downloading and completed tasks, filter out pending/paused/failed
        this.queue = this.queue.filter(t => t.status === 'downloading' || t.status === 'completed');
        this.notify();
    }

    public pauseTask(id: string): void {
        const task = this.queue.find(t => t.id === id);
        if (!task) return;

        if (task.status === 'downloading') {
            task.status = 'paused';

            const controller = this.activeControllers.get(id);
            if (controller) {
                controller.abortController.abort();
                controller.writer.destroy();
                this.activeControllers.delete(id);
            }
            console.log(`[Downloader] Paused downloading task: ${task.filename}`);
        } else if (task.status === 'pending') {
            task.status = 'paused';
            console.log(`[Downloader] Paused pending task: ${task.filename}`);
        }
        this.notify();
    }

    public resumeTask(id: string): void {
        const task = this.queue.find(t => t.id === id);
        if (!task) return;

        if (task.status === 'paused') {
            task.status = 'pending';
            console.log(`[Downloader] Resumed task: ${task.filename}`);
            this.notify();
            this.processQueue();
        }
    }

    public removeTask(id: string): void {
        const index = this.queue.findIndex(t => t.id === id);
        if (index === -1) return;

        const task = this.queue[index]!;
        if (task.status === 'downloading') {
            const controller = this.activeControllers.get(id);
            if (controller) {
                controller.abortController.abort();
                controller.writer.destroy();
                this.activeControllers.delete(id);
            }
        }

        this.queue.splice(index, 1);
        console.log(`[Downloader] Removed task: ${task.filename}`);

        if (task.status !== 'completed') {
            const filePath = path.join(this.downloadDir, task.filename);
            if (fs.existsSync(filePath)) {
                try {
                    fs.unlinkSync(filePath);
                } catch (e) {
                    // Ignore lock/access errors
                }
            }
        }

        this.notify();
        this.processQueue();
    }

    private pruneQueue(): void {
        if (this.queue.length <= 50) return;

        // Find all completed or failed tasks that can be removed
        const removableIndices: number[] = [];
        this.queue.forEach((task, index) => {
            if (task.status === 'completed' || task.status === 'failed') {
                removableIndices.push(index);
            }
        });

        const toRemoveCount = this.queue.length - 50;
        if (toRemoveCount > 0 && removableIndices.length > 0) {
            const removableIds = new Set<string>();
            for (let i = 0; i < Math.min(toRemoveCount, removableIndices.length); i++) {
                const idx = removableIndices[i];
                if (idx !== undefined && this.queue[idx]) {
                    removableIds.add(this.queue[idx]!.id);
                }
            }
            this.queue = this.queue.filter(t => !removableIds.has(t.id));
        }
    }

    private notify(): void {
        this.pruneQueue();
        this.onStatusChange([...this.queue]);
    }

    private processQueue(): void {
        // Count currently downloading tasks
        const downloadingCount = this.queue.filter(t => t.status === 'downloading').length;
        const availableSlots = this.MAX_CONCURRENT - downloadingCount;

        if (availableSlots <= 0) {
            return; // Max concurrent downloads reached
        }

        // Find up to 'availableSlots' pending tasks
        const pendingTasks = this.queue.filter(t => t.status === 'pending').slice(0, availableSlots);

        for (const task of pendingTasks) {
            // Start each task asynchronously
            this.startDownload(task);
        }
    }

    private async startDownload(task: DownloadTask): Promise<void> {
        task.status = 'downloading';
        this.notify();

        const abortController = new AbortController();
        const filePath = path.join(this.downloadDir, task.filename);

        // Double check if file exists locally before starting HTTP stream
        if (fs.existsSync(filePath)) {
            try {
                const stats = fs.statSync(filePath);
                if (stats.size > 0 && task.downloadedBytes === 0) {
                    let isMatch = true;
                    if (task.filename.toLowerCase().endsWith('.mp3')) {
                        const tags = NodeID3.read(filePath);
                        const localArtist = tags.artist ? String(tags.artist).trim() : '';
                        const targetArtist = task.creator ? String(task.creator).trim() : '';
                        if (localArtist !== targetArtist) {
                            isMatch = false;
                        }
                    }

                    if (isMatch) {
                        console.log(`[Downloader] File "${task.filename}" already exists on disk with matching artist. Skipping download.`);
                        task.status = 'completed';
                        task.progress = 100;
                        task.totalBytes = stats.size;
                        task.downloadedBytes = stats.size;
                        this.notify();
                        setTimeout(() => this.processQueue(), 100);
                        return;
                    }
                }
            } catch (e) {
            }
        }

        try {
            console.log(`[Downloader] [Concurrent] Starting download for: ${task.filename}`);

            const headers: Record<string, string> = {
                'User-Agent': 'Mozilla/5.0 (Windows NT 10.0; Win64; x64)'
            };

            if (task.downloadedBytes > 0) {
                headers['Range'] = `bytes=${task.downloadedBytes}-`;
                console.log(`[Downloader] Resuming ${task.filename} from ${task.downloadedBytes} bytes`);
            }

            const response = await axios({
                method: 'get',
                url: task.url,
                responseType: 'stream',
                timeout: 30000,
                signal: abortController.signal,
                headers
            });

            const isResume = response.status === 206 && task.downloadedBytes > 0;

            if (isResume) {
                console.log(`[Downloader] Resuming accepted for ${task.filename}`);
            } else {
                if (task.downloadedBytes > 0) {
                    console.log(`[Downloader] Resuming declined for ${task.filename}. Fetching from scratch.`);
                }
                task.downloadedBytes = 0;
                task.progress = 0;
            }

            const contentLength = parseInt(String(response.headers['content-length'] || '0'), 10);
            if (isResume) {
                if (!task.totalBytes) {
                    task.totalBytes = task.downloadedBytes + contentLength;
                }
            } else {
                task.totalBytes = contentLength;
            }

            const writer = fs.createWriteStream(filePath, {flags: isResume ? 'a' : 'w'});

            // Save active controller for pause/remove control
            this.activeControllers.set(task.id, {abortController, writer});

            let lastNotifyTime = Date.now();
            let streamError = false;

            response.data.on('data', (chunk: Buffer) => {
                task.downloadedBytes += chunk.length;

                if (task.totalBytes > 0) {
                    task.progress = Math.min(99, Math.round((task.downloadedBytes / task.totalBytes) * 100));
                } else {
                    task.progress = Math.min(99, Math.round((task.downloadedBytes / (1024 * 1024 * 50)) * 100));
                }

                const now = Date.now();
                if (now - lastNotifyTime > 300) {
                    this.notify();
                    lastNotifyTime = now;
                }
            });

            response.data.pipe(writer);

            await new Promise<void>((resolve, reject) => {
                writer.on('finish', () => {
                    if (!streamError) {
                        task.status = 'completed';
                        task.progress = 100;
                        console.log(`[Downloader] Download completed: ${task.filename}`);

                        // Write ID3 tags for MP3 audio
                        if (task.filename.toLowerCase().endsWith('.mp3')) {
                            try {
                                const title = path.basename(task.filename, path.extname(task.filename));
                                const tags: any = {title};
                                if (task.creator) {
                                    tags.artist = task.creator;
                                }
                                const success = NodeID3.write(tags, filePath);
                                if (success) {
                                    console.log(`[Downloader] ID3 tags written to ${task.filename}.`);
                                }
                            } catch (tagErr: any) {
                                console.error(`[Downloader] Error writing ID3 tags for ${task.filename}:`, tagErr.message);
                            }
                        }

                        resolve();
                    } else {
                        reject(new Error('Stream error occurred during piping'));
                    }
                });

                writer.on('error', (err) => {
                    streamError = true;
                    reject(err);
                });

                response.data.on('error', (err: any) => {
                    streamError = true;
                    reject(err);
                });
            });

        } catch (err: any) {
            const currentStatus = this.queue.find(t => t.id === task.id)?.status;
            if (axios.isCancel(err) || err.code === 'ERR_CANCELED' || currentStatus === 'paused') {
                console.log(`[Downloader] Task paused: ${task.filename}`);
            } else {
                console.error(`[Downloader] Download failed for ${task.filename}:`, err.message);
                task.status = 'failed';
                task.error = err.message || 'Unknown network error';
            }
        } finally {
            this.activeControllers.delete(task.id);
            this.notify();
            setTimeout(() => this.processQueue(), 500);
        }
    }
}
