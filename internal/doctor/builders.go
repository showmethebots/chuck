package doctor

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
)

// checkBuilders runs engine.checkBuilder's test on each builder loop.json
// names: its bot user is an App's, the App is the configured one, and it
// holds no forbidden permission.
func (r *run) checkBuilders() {
	const c = "builders"
	if r.loop == nil {
		return // loop.json's row already missed
	}
	if len(r.loop.Builders) == 0 {
		r.pass(c, "loop.json names none")
		return
	}
	for _, name := range r.loop.Builders {
		b, ok := config.Builder{}, false
		if r.opt.Chuck != nil {
			b, ok = r.opt.Chuck.Builder(name)
		}
		check := "builder " + name
		if !ok {
			r.miss(check, "it is not in chuck.yaml", FixOperator)
			continue
		}
		if why := r.builderRefusal(b); why != "" {
			r.miss(check, why, FixBuilder)
		} else {
			r.pass(check, "")
		}
	}
}

func (r *run) builderRefusal(b config.Builder) string {
	raw, err := r.rd.Get(r.ctx, fmt.Sprintf("/user/%d", b.BotID))
	var u github.User
	if err == nil {
		err = json.Unmarshal(raw, &u)
	}
	if err != nil {
		return readErr(fmt.Sprintf("its bot user %d", b.BotID), err)
	}
	slug, isBot := strings.CutSuffix(u.Login, "[bot]")
	if !isBot || slug == "" || u.ID != b.BotID {
		return fmt.Sprintf("its bot_id %d is not an App's bot user", b.BotID)
	}
	raw, err = r.rd.Get(r.ctx, "/apps/"+slug)
	var app github.AppInfo
	if err == nil {
		err = json.Unmarshal(raw, &app)
	}
	if err != nil {
		return readErr(fmt.Sprintf("its App's permissions for bot_id %d", b.BotID), err)
	}
	if app.ID != b.AppID {
		return fmt.Sprintf("its bot_id %d belongs to App %d, not app_id %d", b.BotID, app.ID, b.AppID)
	}
	return github.BuilderPermissionRefusal(app.Permissions)
}
