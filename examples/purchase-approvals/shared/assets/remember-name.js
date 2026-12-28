const who = document.getElementById("name");
who.value = localStorage.getItem("name") || "";
who.addEventListener("input", () => localStorage.setItem("name", who.value));
document.addEventListener("submit", (event) => {
  if (who.reportValidity()) event.target.elements.namedItem("name").value = who.value;
  else event.preventDefault();
});
