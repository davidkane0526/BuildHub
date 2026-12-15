"use strict";

const grantField = document.getElementById("setup-grant");
const tokenFields = document.getElementById("setup-token-fields");
const fragment = window.location.hash.match(/^#setup=(\d{1,12}-[0-9a-f]{32}\.[0-9a-f]{64})$/);
if (fragment && grantField) {
  grantField.value = fragment[1];
  window.history.replaceState(null, "", window.location.pathname + window.location.search);
}
if (grantField && grantField.value && tokenFields) {
  tokenFields.disabled = true;
  tokenFields.hidden = true;
}
