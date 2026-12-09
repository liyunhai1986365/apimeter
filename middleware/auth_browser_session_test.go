package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestBrowserSessionAuthDoesNotRequireNewAPIUserHeader(t *testing.T) {
	originalDB := model.DB
	originalRedisEnabled := common.RedisEnabled
	common.RedisEnabled = false
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:browser-session-auth-%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}))
	model.DB = db
	require.NoError(t, db.Create(&model.User{
		Id: 42, Username: "browser-user", Password: "hashed", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AffCode: "bsat",
	}).Error)
	bundle, err := service.CreateLoginSession(42, "password", "127.0.0.1", "browser-session-auth-test")
	require.NoError(t, err)
	identity, internal, err := service.ParseDashboardAccessToken(bundle.AccessToken)
	require.NoError(t, err)
	require.True(t, internal)
	t.Cleanup(func() {
		model.DB = originalDB
		common.RedisEnabled = originalRedisEnabled
	})

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(sessions.Sessions("session", cookie.NewStore([]byte("browser-session-auth-test"))))
	router.GET("/login", func(c *gin.Context) {
		session := sessions.Default(c)
		session.Set("id", 42)
		session.Set("username", "browser-user")
		session.Set("role", common.RoleCommonUser)
		session.Set("status", common.UserStatusEnabled)
		session.Set("session_id", bundle.Session.SID)
		session.Set("auth_version", identity.UserAuthVersion)
		session.Set("session_version", identity.SessionVersion)
		require.NoError(t, session.Save())
		c.Status(http.StatusNoContent)
	})
	router.GET("/authorize", BrowserSessionAuth(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"id": c.GetInt("id")})
	})

	playgroundCalls := 0
	router.POST("/pg/chat/completions", UserAuth(), MatchPlaygroundViewer, func(c *gin.Context) {
		playgroundCalls++
		c.Status(http.StatusNoContent)
	})

	login := httptest.NewRecorder()
	router.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/login", nil))
	require.NotEmpty(t, login.Result().Cookies())

	request := httptest.NewRequest(http.MethodGet, "/authorize", nil)
	request.AddCookie(login.Result().Cookies()[0])
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"id":42`)

	for _, tc := range []struct {
		name    string
		headers []string
		status  int
	}{
		{"missing legacy header", nil, http.StatusNoContent},
		{"matching tab", []string{"42"}, http.StatusNoContent},
		{"previous user", []string{"41"}, http.StatusForbidden},
		{"ambiguous users", []string{"42", "41"}, http.StatusForbidden},
		{"malformed id", []string{"no user"}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", nil)
			req.AddCookie(login.Result().Cookies()[0])
			for _, user := range tc.headers {
				req.Header.Add("New-Api-User", user)
			}
			before := playgroundCalls
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			if tc.status == http.StatusForbidden {
				require.Equal(t, before, playgroundCalls)
				require.Contains(t, response.Body.String(), `"code":"access_denied"`)
			} else {
				require.Equal(t, before+1, playgroundCalls)
			}
		})
	}
}
