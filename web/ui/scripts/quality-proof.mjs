// A fault on purpose, to prove that the scan blocks it. The next commit removes this file.
function greet(name) {
  return `Hello ${name}`;
}

console.log(greet("KSail", "unused"));
