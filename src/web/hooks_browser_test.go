//go:build browser

package web

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The part of the service page with its two questions, then the answer
// with the new secret: the script opens it with a second load of the page.
func TestWebhookPagesInABrowser(t *testing.T) {
	s := shop(t)
	// The longest names of a service, a branch and a domain.
	name, branch := strings.Repeat("x", 64), strings.Repeat("r", 255)
	if _, err := s.db.Exec("UPDATE services SET name=?,kind='git',source='https://github.com/org/repo',branch=?", name, branch); err != nil {
		t.Fatal(err)
	}
	host := strings.Repeat(strings.Repeat("z", 63)+".", 3) + strings.Repeat("z", 57) + ".org"
	secret, answer := s.makeHook(t, host, "https")
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 if(document.getElementById("callers")){document.title=[sessionStorage.service,...`+widths+`].join();return;}
 const open=["hook-new","hook-remove"].flatMap(id=>{
 const dialog=document.getElementById(id);
 document.querySelector("[popovertarget="+id+"]").click();
 const shown=dialog.checkVisibility()&&dialog.getBoundingClientRect().right<=innerWidth;
 dialog.querySelector("[popovertargetaction=hide]").click();
 return [shown,dialog.checkVisibility()];
 });
 sessionStorage.service=[...open,...`+widths+`].join();
 location.reload();
 });`, func(w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, strings.Replace(answer, "</body>", `<script src="/test.js"></script></body>`, 1))
		return true
	}, "/services/1")
	wantText(t, page, "<title>true,false,true,false,true,true,true,true,true,true</title>", "https://"+host+"/hooks/", secret, branch)
}

// The choice shows only for a Git source, as a small box before its text.
func TestDeployOnPushInTheFormPage(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 const form=document.querySelector(".editor");
 form.closest("details").open=true;
 const select=form.querySelector("select"),box=form.querySelector("[name=on_push]");
 select.value="image";
 const image=box.checkVisibility();
 select.value="git";
 const size=box.getBoundingClientRect();
 document.title=[image,box.checkVisibility(),box.checked,size.width<=24&&size.height<=24,...`+widths+`].join();
 });`, func(http.ResponseWriter) bool { return false }, "/projects")
	wantText(t, page, "<title>false,true,true,true,true,true,true</title>")
}
