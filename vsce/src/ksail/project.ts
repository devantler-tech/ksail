import { AsyncLocalStorage } from "node:async_hooks";
import { lstat, readFile } from "node:fs/promises";
import { dirname, join } from "node:path";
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
export async function findProject(): Promise<string | undefined> {
  let dir = workingDirectory();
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

/** Record the project file's path and contents and return a check for the same file state. */
export async function captureUpdateConfig(): Promise<() => Promise<void>> {
  async function snapshot() {
    try {
      const path = await findProject();
      if (path) { return { path, contents: await readFile(path) }; }
    } catch (error) {
      throw new Error("Cannot read the project's ksail.yaml. Check the file, then run Update Cluster again", { cause: error });
    }
    throw new Error("Cannot find the project's ksail.yaml. Open the project folder, then run Update Cluster again");
  }

  const preview = await snapshot();
  return async () => {
    const current = await snapshot();
    if (current.path !== preview.path || !current.contents.equals(preview.contents)) {
      throw new Error("The project's ksail.yaml changed. Run Update Cluster again to see what would change");
    }
  };
}
