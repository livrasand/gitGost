package github

var anonNoticeBody = "*gitGost helps developers protect their privacy by removing identifying information from commits and squashing changes.*\n\n" +
	"*While this may limit context for maintainers, remember that not everyone enjoys the same freedoms. For some, privacy is a necessity.*\n\n" +
	"*Learn more at [gitGost](https://gitgost.livrasand.com).*"

var anonNotice = "\n\n---\n\n" + anonNoticeBody

var anonCommentFootnote = "[^1]: gitGost anonimiza commits y elimina metadatos identificables para proteger la privacidad del autor. " +
	"Esto puede reducir contexto para el mantenimiento, pero para algunas personas la privacidad no es opcional. " +
	"Más info: [gitGost](https://gitgost.livrasand.com)."

func AnonNotice() string {
	return anonNotice
}

func AnonNoticeBody() string {
	return anonNoticeBody
}

func CommentFootnote() string {
	return anonCommentFootnote
}
