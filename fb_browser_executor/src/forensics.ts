import fs from "node:fs";
import path from "node:path";
import type { Page } from "patchright";

export class ForensicsStore {
  private dir: string;
  private maxBytes: number;
  private maxAgeMs: number;

  constructor(dir: string, maxMB: number, maxDays: number) {
    this.dir = dir;
    this.maxBytes = Math.max(20, maxMB) * 1024 * 1024;
    this.maxAgeMs = Math.max(1, maxDays) * 24 * 60 * 60 * 1000;
    fs.mkdirSync(this.dir, { recursive: true });
  }

  async captureScreenshot(page: Page, clientOrderId: string, tag: string): Promise<string | undefined> {
    try {
      const safeId = clientOrderId.replace(/[^a-zA-Z0-9_-]/g, "_").slice(0, 48);
      const fileName = `${Date.now()}_${safeId}_${tag}.jpg`;
      const fullPath = path.join(this.dir, fileName);
      await page.screenshot({ path: fullPath, type: "jpeg", quality: 60, fullPage: false });
      this.cleanup();
      return fullPath;
    } catch {
      return undefined;
    }
  }

  writeAuditJson(clientOrderId: string, payload: unknown): string | undefined {
    try {
      const safeId = clientOrderId.replace(/[^a-zA-Z0-9_-]/g, "_").slice(0, 48);
      const fileName = `${Date.now()}_${safeId}_audit.json`;
      const fullPath = path.join(this.dir, fileName);
      fs.writeFileSync(fullPath, JSON.stringify(payload, null, 2), "utf-8");
      this.cleanup();
      return fullPath;
    } catch {
      return undefined;
    }
  }

  cleanup(): void {
    try {
      const now = Date.now();
      const entries = fs
        .readdirSync(this.dir)
        .map((name) => {
          const full = path.join(this.dir, name);
          const stat = fs.statSync(full);
          return { full, size: stat.size, mtimeMs: stat.mtimeMs };
        })
        .sort((a, b) => a.mtimeMs - b.mtimeMs);

      let total = 0;
      const kept: typeof entries = [];
      for (const e of entries) {
        if (now - e.mtimeMs > this.maxAgeMs) {
          fs.rmSync(e.full, { force: true });
          continue;
        }
        kept.push(e);
        total += e.size;
      }
      for (const e of kept) {
        if (total <= this.maxBytes) break;
        fs.rmSync(e.full, { force: true });
        total -= e.size;
      }
    } catch {
      // ignore cleanup failures
    }
  }
}
