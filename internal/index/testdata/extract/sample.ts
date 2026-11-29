import { IEventKeys } from './event-name';

/**
 * function fakeInComment() {}
 */
export enum PageStatus {
  NONE,
  LOADING = 2,
}

export interface IImage {
  height?: number;
  url: string;
  load(src: string): Promise<void>;
}

export type Func<T> = (...args: any[]) => T;

export const retry = <T>(fn: () => Promise<T>, retryCount = 3): Promise<T> => {
  return fn();
};

export const ConfigProvider: FC<Props> = ({
  children,
}) => {
  const inner = () => 1;
  return children;
};

export const DEFAULT_TIMEOUT = 3000;
let counter = 0;
const tpl = `class FakeInTemplate {`;

export default class LogReporter extends Base {
  private queue: string[] = [];
  static instance?: LogReporter;
  constructor(private readonly key: string) {
    super();
  }
  async send(event: IEventKeys): Promise<void> {
    if (this.queue.length) {
      return;
    }
  }
  flush = async () => {
    this.queue = [];
  };
  get size(): number {
    return this.queue.length;
  }
}

export async function* streamLogs(n: number) {}

declare namespace Lynx.Bridge {
  function call(name: string): void;
}
