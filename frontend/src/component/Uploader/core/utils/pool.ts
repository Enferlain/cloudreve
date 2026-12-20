import { ProcessingTaskDuplicatedError } from "../errors";
import Base from "../uploader/base";

export interface QueueContent {
  uploader: Base;
  resolve: () => void;
  reject: (err?: unknown) => void;
}

export class Pool {
  queue: Array<QueueContent | undefined> = [];
  private queueHead = 0;
  private checking = false;
  processing: Array<QueueContent> = [];
  onPoolEmpty?: () => void;

  constructor(
    public limit: number,
    onPoolEmpty?: () => void,
  ) {
    this.onPoolEmpty = onPoolEmpty;
  }

  public get pendingCount(): number {
    return this.queue.length - this.queueHead;
  }

  enqueue(uploader: Base) {
    return new Promise<void>((resolve, reject) => {
      this.queue.push({
        uploader,
        resolve,
        reject,
      });
      this.check();
    });
  }

  release(item: QueueContent) {
    const idx = this.processing.indexOf(item);
    if (idx > -1) {
      this.processing.splice(idx, 1);
    }
    if (!this.checking) {
      if (this.pendingCount > 0) {
        this.check();
      } else if (this.processing.length === 0) {
        this.compactQueue();
        this.onPoolEmpty?.();
      }
    }
  }

  private compactQueue() {
    if (this.queueHead === 0) {
      return;
    }
    if (this.queueHead >= this.queue.length) {
      this.queue.length = 0;
      this.queueHead = 0;
      return;
    }
    if (this.queueHead >= 1024 && this.queueHead * 2 >= this.queue.length) {
      this.queue = this.queue.slice(this.queueHead);
      this.queueHead = 0;
    }
  }

  run(item: QueueContent) {
    if (
      this.processing.findIndex(
        (v) => v.uploader.task.dst == item.uploader.task.dst && v.uploader.task.file.name == item.uploader.task.name,
      ) > -1
    ) {
      // Duplicate active task name in the same destination.
      item.reject(new ProcessingTaskDuplicatedError());
      return;
    }

    this.processing.push(item);
    item.uploader.run().then(
      () => {
        item.resolve();
        this.release(item);
      },
      (err) => {
        item.reject(err);
        this.release(item);
      },
    );
  }

  check() {
    if (this.checking) {
      return;
    }
    this.checking = true;
    let progressed = false;
    try {
      while (this.processing.length < this.limit && this.queueHead < this.queue.length) {
        const idx = this.queueHead++;
        const item = this.queue[idx];
        // Clear popped slot immediately so completed/canceled tasks are GC-eligible.
        this.queue[idx] = undefined;
        this.compactQueue();
        if (item) {
          progressed = true;
          this.run(item);
        }
      }
      if (progressed && this.pendingCount === 0 && this.processing.length === 0) {
        this.compactQueue();
        this.onPoolEmpty?.();
      }
    } finally {
      this.checking = false;
    }
  }
}
