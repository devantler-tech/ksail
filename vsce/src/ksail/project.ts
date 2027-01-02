import { AsyncLocalStorage } from "node:async_hooks";
import { constants } from "node:fs";
import { lstat, open } from "node:fs/promises";
import { userInfo } from "node:os";
import { dirname, join, resolve } from "node:path";
import * as vscode from "vscode";

// Keep each command's lookups and writes together, even across overlapping wizards.
const selected = new AsyncLocalStorage<string>();

export function workingDirectory(): string | undefined {
  return selected.getStore() ?? vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
}

export async function inProject(
  run: () => Promise<void>, needsFolder = false
): Promise<void> {
  const folders = vscode.workspace.workspaceFolders ?? [];
  if (selected.getStore() || folders.length === 1 || (!folders.length && !needsFolder)) {
    await run();
    return;
  }
  const uri = folders.length
    ? (await vscode.window.showWorkspaceFolderPick({ placeHolder: "Choose the KSail project folder" }))?.uri
    : (await vscode.window.showOpenDialog({
      title: "Choose the KSail project folder",
      canSelectFiles: false, canSelectFolders: true, canSelectMany: false,
    }))?.[0];
  if (!uri) {return;}
  await selected.run(uri.fsPath, run);
}

/** Mirror KSail's search through parent directories, including broken links. */
export async function findProject(dir = workingDirectory()): Promise<string | undefined> {
  while (dir) {
    const file = join(dir, "ksail.yaml");
    try {
      await lstat(file);
      return file;
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "ENOENT") {throw error;}
    }
    const parent = dirname(dir);
    if (parent === dir) {break;}
    dir = parent;
  }
  return undefined;
}

// Viper searches supported extensions in this order, then tries the unadorned name as YAML.
const configNames = [
  "ksail.json", "ksail.toml", "ksail.yaml", "ksail.yml", "ksail.properties", "ksail.props", "ksail.prop",
  "ksail.hcl", "ksail.tfvars", "ksail.dotenv", "ksail.env", "ksail.ini", "ksail",
];

/** Record the configuration file KSail would select and return a check for the same file state. */
export async function captureUpdateConfig(): Promise<() => Promise<void>> {
  const cwd = workingDirectory() ?? process.cwd();

  async function snapshot() {
    try {
      // Match configureViperPaths and addParentDirectoriesToViperPaths in the KSail CLI.
      const directories = [join(userInfo().homedir, ".ksail"), resolve(cwd, "/etc/ksail")];
      const project = await findProject(cwd);
      if (project) {
        directories.push(dirname(project));
      }

      for (const directory of directories) {
        for (const name of configNames) {
          const path = join(directory, name);
          const file = await open(path, constants.O_RDONLY | (constants.O_NONBLOCK ?? 0))
            .catch((error: NodeJS.ErrnoException) => {
              if (["ENOENT", "ENOTDIR", "EISDIR", "ELOOP"].includes(error.code ?? "")) {
                return undefined;
              }
              throw error;
            });
          if (!file) { continue; }
          try {
            // Validate and read the opened file, even if the path is replaced in the meantime.
            const info = await file.stat();
            if (info.isDirectory()) { continue; }
            if (!info.isFile()) {
              throw new Error("KSail configuration is not a regular file");
            }
            return { path, contents: await file.readFile() };
          } finally {
            await file.close();
          }
        }
      }
      return undefined;
    } catch (error) {
      throw new Error("Cannot read the KSail configuration. Check the file, then run Update Cluster again", { cause: error });
    }
  }

  const preview = await snapshot();
  return async () => {
    const current = await snapshot();
    const sameContents = !current || !preview || current.contents.equals(preview.contents);
    if (current?.path !== preview?.path || !sameContents) {
      throw new Error("The KSail configuration changed. Run Update Cluster again to see what would change");
    }
  };
}
