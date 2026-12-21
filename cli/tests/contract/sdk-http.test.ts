import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { it, expect } from "vitest";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { createProgram } from "../../src/program.js";
import { compose } from "../../src/composition.js";
import { dispatch } from "../../src/main.js";
import { State } from "../../src/platform/state.js";
import type { Terminal } from "../../src/platform/terminal.js";

it("runs Commander login and file commands through real SDK HTTP with separate terminal streams", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cr-http-"));
  const state = new State(dir);

  await state.write("config.json", {
    version: 1,
    selected: "test",
    profiles: {
      test: { endpoint: "https://cloudreve.test", credentialStore: "file" },
    },
  });

  let output = "";

  const io: Terminal = {
    write: async (value) => {
      output += String(value);
    },
    diagnostic: async () => {
      throw Error("unexpected diagnostic");
    },
    input: async () => Buffer.from("not-a-real-password"),
    secret: async () => {
      throw Error("unexpected prompt");
    },
    confirm: async () => false,
  };

  const server = setupServer(
    http.get("https://cloudreve.test/api/v4/site/config/:section", () =>
      HttpResponse.json({ code: 0, data: { login_captcha: false } }),
    ),
    http.get("https://cloudreve.test/api/v4/site/ping", () =>
      HttpResponse.json({ code: 0, data: "4.19.0-alpha.1-pro" }),
    ),
    http.get("https://cloudreve.test/api/v4/session/prepare", () =>
      HttpResponse.json({ code: 0, data: { password_enabled: true } }),
    ),
    http.post("https://cloudreve.test/api/v4/session/token", async ({ request }) => {
      expect(await request.json()).toMatchObject({
        email: "me@example.test",
        password: "not-a-real-password",
      });

      return HttpResponse.json({
        code: 0,
        data: {
          user: { id: "account", nickname: "Name" },
          token: {
            access_token: "test-access",
            refresh_token: "test-refresh",
            access_expires: "2030-01-01",
            refresh_expires: "2031-01-01",
          },
        },
      });
    }),
    http.get("https://cloudreve.test/api/v4/file/info", ({ request }) => {
      expect(request.headers.get("Authorization")).toBe("Bearer test-access");
      expect(new URL(request.url).searchParams.get("uri")).toBe("cloudreve://my/a");

      return HttpResponse.json({
        code: 0,
        data: {
          id: "file",
          name: "a",
          path: "cloudreve://my/a",
          type: 0,
          size: 4,
          created_at: "",
          updated_at: "",
        },
      });
    }),
  );

  server.listen({ onUnhandledRequest: "error" });

  try {
    const invoke = async (args: string[]) => {
      output = "";

      await createProgram(async (inv) => {
        const c = await compose(inv, io, new AbortController().signal);

        try {
          await dispatch(c);
        } finally {
          await c.dispose();
        }
      }).parseAsync([...args, "--config-dir", dir, "--json", "--no-prompt"], {
        from: "user",
      });

      return JSON.parse(output);
    };

    const login = await invoke(["auth", "login", "--email", "me@example.test", "--password-stdin"]);

    expect(login.data.account.id).toBe("account");
    expect(output).not.toContain("test-access");

    const file = await invoke(["stat", "/my/a"]);

    expect(file.data.displayPath).toBe("/my/a");
    expect(file.data.size).toBe(4);
  } finally {
    server.close();
    rmSync(dir, { recursive: true });
  }
});

it("uses the real anonymous SDK without consulting account credentials", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cr-public-"));
  const state = new State(dir);

  await state.write("config.json", {
    version: 1,
    selected: "public",
    profiles: {
      public: {
        id: "public",
        endpoint: "https://cloudreve.test",
        credentialStore: "native",
      },
    },
  });

  let calls = 0;
  let output = "";

  const server = setupServer(
    http.get("https://cloudreve.test/api/v4/site/ping", () =>
      HttpResponse.json({ code: 0, data: "4.18.0" }),
    ),
    http.get("https://cloudreve.test/api/v4/file/info", ({ request }) => {
      calls++;
      expect(request.headers.get("authorization")).toBeNull();
      expect(request.headers.get("cookie")).toBeNull();
      expect(new URL(request.url).searchParams.get("uri")).toBe("cloudreve://id:private@share/a");

      return HttpResponse.json({
        code: 0,
        data: {
          id: "f",
          name: "a",
          path: "cloudreve://id:private@share/a",
          type: 0,
          size: 1,
        },
      });
    }),
  );

  server.listen({ onUnhandledRequest: "error" });

  try {
    const { parse } = await import("../../src/program.js");

    const io: Terminal = {
      write: async (data) => {
        output += String(data);
      },
      diagnostic: async () => {},
      input: async () => Buffer.from("private\n"),
      secret: async () => {
        throw Error("unexpected prompt");
      },
      confirm: async () => false,
    };

    const c = await compose(
      parse([
        "stat",
        "/share/id/a",
        "--guest",
        "--share-password-stdin",
        "--config-dir",
        dir,
        "--json",
      ]),
      io,
      new AbortController().signal,
    );

    await dispatch(c);
    expect(calls).toBe(1);
    expect(output).not.toContain("private");
    await c.dispose();

    await expect(
      compose(
        parse(["stat", "/share/id/a", "--guest", "--share-password-stdin", "--config-dir", dir]),
        { ...io, input: async () => Buffer.from("") },
        new AbortController().signal,
      ),
    ).rejects.toThrow("must not be empty");
  } finally {
    server.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

it("blocks incompatible authenticated, guest, login and direct-link operations before backend work", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cr-version-"));
  const state = new State(dir);

  await state.write("config.json", {
    version: 1,
    selected: "p",
    profiles: {
      p: {
        id: "p",
        endpoint: "https://version.test",
        accountId: "a",
        credentialStore: "file",
      },
    },
  });

  let version = "4.16.1";
  let probes = 0;
  let unexpected = 0;
  let inputReads = 0;

  const server = setupServer(
    http.get("https://version.test/api/v4/site/ping", ({ request }) => {
      probes++;
      expect(request.headers.get("authorization")).toBeNull();

      return HttpResponse.json({ code: 0, data: version });
    }),
    http.all("https://version.test/*", () => {
      unexpected++;

      return new HttpResponse(null, { status: 500 });
    }),
  );

  server.listen({ onUnhandledRequest: "error" });

  const io: Terminal = {
    write: async () => {},
    diagnostic: async () => {},
    input: async () => {
      inputReads++;

      return Buffer.from("secret");
    },
    secret: async () => {
      throw Error("unexpected prompt");
    },
    confirm: async () => {
      throw Error("unexpected confirmation");
    },
  };

  const invoke = async (args: string[]) => {
    const { parse } = await import("../../src/program.js");

    const c = await compose(
      parse([...args, "--config-dir", dir]),
      io,
      new AbortController().signal,
    );

    try {
      return await dispatch(c);
    } finally {
      await c.dispose();
    }
  };

  try {
    for (const args of [
      ["stat", "/my/file"],
      ["stat", "/share/id/file", "--guest"],
      ["auth", "login", "--email", "a@example.test", "--password-stdin"],
      ["cp", "https://version.test/f/id/name", "local:/unused"],
    ]) {
      await expect(invoke(args)).rejects.toThrow("Cloudreve API compatibility");
    }

    expect(probes).toBe(4);
    expect(inputReads).toBe(0);
    expect(unexpected).toBe(0);
    version = "4.17.0";
    await expect(invoke(["trash", "empty", "--yes"])).rejects.toThrow("no deletion was attempted");
    expect(unexpected).toBe(0);
    version = "5.0.0";
    await expect(invoke(["server", "info"])).resolves.toBeUndefined();
  } finally {
    server.close();
    rmSync(dir, { recursive: true });
  }
});

it("serializes last_modified through real SDK uploads.create and preserves provenance on download", async () => {
  const { stat, utimes, writeFile } = await import("node:fs/promises");
  const dir = mkdtempSync(join(tmpdir(), "cr-ts-sdk-"));
  const state = new State(dir);

  await state.write("config.json", {
    version: 1,
    selected: "test",
    profiles: {
      test: {
        endpoint: "https://cloudreve.test",
        credentialStore: "file",
      },
    },
  });

  const srcPath = join(dir, "source.bin");
  const targetSec = 1700000005.25; // odd second + sub-second
  await writeFile(srcPath, "hello");
  const targetDate = new Date(Math.floor(targetSec * 1000));
  await utimes(srcPath, targetDate, targetDate);

  const dstPath = join(dir, "downloaded.bin");
  let uploaded = false;
  const capturedBodies: Record<string, unknown>[] = [];
  let infoPayload: Record<string, unknown> = {
    id: "f1",
    name: "source.bin",
    path: "cloudreve://my/source.bin",
    type: 0,
    size: 5,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: new Date(targetSec * 1000).toISOString(),
    source_created_at: "2019-04-03T02:01:59.654Z",
    last_modified_is_source: true,
    last_modified_unknown: false,
    primary_entity: "ent-1",
  };

  const server = setupServer(
    http.get("https://cloudreve.test/api/v4/site/config/:section", () =>
      HttpResponse.json({ code: 0, data: { login_captcha: false } }),
    ),
    http.get("https://cloudreve.test/api/v4/site/ping", () =>
      HttpResponse.json({ code: 0, data: "4.23.0" }),
    ),
    http.get("https://cloudreve.test/api/v4/session/prepare", () =>
      HttpResponse.json({ code: 0, data: { password_enabled: true } }),
    ),
    http.post("https://cloudreve.test/api/v4/session/token", () =>
      HttpResponse.json({
        code: 0,
        data: {
          user: { id: "acc", nickname: "Name" },
          token: {
            access_token: "test-access",
            refresh_token: "test-refresh",
            access_expires: "2030-01-01",
            refresh_expires: "2031-01-01",
          },
        },
      }),
    ),
    http.get("https://cloudreve.test/api/v4/file", () =>
      HttpResponse.json({
        code: 0,
        data: {
          parent: {
            id: "root",
            name: "my",
            path: "cloudreve://my/",
            type: 1,
            size: 0,
          },
          files: [],
          pagination: { page: 0, page_size: 1, total_items: 0 },
          props: {},
          storage_policy: { id: "pol-1", type: "local" },
        },
      }),
    ),
    http.put("https://cloudreve.test/api/v4/file/upload", async ({ request }) => {
      uploaded = true;
      capturedBodies.push((await request.json()) as Record<string, unknown>);
      return HttpResponse.json({
        code: 0,
        data: {
          session_id: "sess-1",
          uri: "cloudreve://my/source.bin",
          expires: 9999999999,
          chunk_size: 0,
          upload_urls: ["https://cloudreve.test/api/v4/file/upload/sess-1/0"],
          credential: "",
          completeURL: "",
          callback_secret: "cb",
          storage_policy: { id: "pol-1", type: "local" },
        },
      });
    }),
    http.post("https://cloudreve.test/api/v4/file/upload/sess-1/0", () =>
      HttpResponse.json({ code: 0, data: {} }),
    ),
    http.get("https://cloudreve.test/api/v4/file/info", ({ request }) => {
      const uri = new URL(request.url).searchParams.get("uri");
      if (uri === "cloudreve://my" || uri === "cloudreve://my/") {
        return HttpResponse.json({
          code: 0,
          data: {
            id: "root",
            name: "my",
            path: "cloudreve://my/",
            type: 1,
            size: 0,
          },
        });
      }
      return uploaded
        ? HttpResponse.json({ code: 0, data: infoPayload })
        : HttpResponse.json({ code: 40016, msg: "not found" });
    }),
    http.post("https://cloudreve.test/api/v4/file/url", () =>
      HttpResponse.json({
        code: 0,
        data: {
          urls: [{ url: "https://storage.test/blob", stream_saver_display_name: "source.bin" }],
          expires: "2030-01-01T00:00:00Z",
        },
      }),
    ),
    http.get("https://storage.test/blob", () => new HttpResponse("hello")),
  );

  server.listen({ onUnhandledRequest: "error" });

  const io: Terminal = {
    write: async () => {},
    diagnostic: async () => {},
    input: async () => Buffer.from("not-a-real-password"),
    secret: async () => {
      throw Error("unexpected prompt");
    },
    confirm: async () => false,
  };

  try {
    const { parse } = await import("../../src/program.js");
    const run = async (args: string[]) => {
      const c = await compose(
        parse([...args, "--config-dir", dir, "--no-prompt"]),
        io,
        new AbortController().signal,
      );
      try {
        return await dispatch(c);
      } finally {
        await c.dispose();
      }
    };

    await run(["auth", "login", "--email", "me@example.test", "--password-stdin"]);

    // 1. Upload through real @cloudreve/sdk v1.1.0:
    //    - last_modified IS serialized verbatim (exact ms, incl. odd second)
    //    - source_created_at IS currently dropped by SDK v1.1.0 requestSpec
    await run(["cp", `local:${srcPath}`, "/my/source.bin"]);
    expect(capturedBodies).toHaveLength(1);
    expect(capturedBodies[0]).toMatchObject({ last_modified: Math.floor(targetSec * 1000) });
    expect(capturedBodies[0]).not.toHaveProperty("source_created_at");

    // 2. Download through real @cloudreve/sdk v1.1.0 restores mtime via utimes.
    await run(["cp", "/my/source.bin", `local:${dstPath}`]);
    const st = await stat(dstPath);
    expect(Math.floor(st.mtimeMs)).toBe(Math.floor(targetSec * 1000));

    // 3. Download of a file with last_modified_unknown=true preserves flag via
    //    FileSchema looseObject and does NOT stamp the unrelated updated_at.
    const unknownDst = join(dir, "unknown.bin");
    infoPayload = {
      ...infoPayload,
      updated_at: "2020-01-01T00:00:00Z",
      last_modified_unknown: true,
    };
    const beforeMs = Date.now();
    await run(["cp", "/my/source.bin", `local:${unknownDst}`]);
    const unknownStat = await stat(unknownDst);
    expect(unknownStat.mtimeMs).toBeGreaterThanOrEqual(beforeMs - 2000);

    // 4. Epoch 0 and pre-1970 timestamps serialize verbatim through @cloudreve/sdk
    //    UploadSpecSchema and restore accurately on download via Date utimes().
    for (const [label, ms] of [
      ["epoch0", 0],
      ["pre1970", -5500],
    ] as const) {
      const sPath = join(dir, `${label}.bin`);
      const dPath = join(dir, `${label}-out.bin`);
      await writeFile(sPath, "hello");
      const d = new Date(ms);
      await utimes(sPath, d, d);
      uploaded = false;
      infoPayload = {
        ...infoPayload,
        updated_at: d.toISOString(),
        last_modified_unknown: false,
      };
      await run(["cp", `local:${sPath}`, "/my/source.bin"]);
      expect(capturedBodies.at(-1)).toMatchObject({ last_modified: ms });
      await run(["cp", "/my/source.bin", `local:${dPath}`]);
      expect(Math.floor((await stat(dPath)).mtimeMs)).toBe(ms);
    }
  } finally {
    server.close();
    rmSync(dir, { recursive: true });
  }
});
