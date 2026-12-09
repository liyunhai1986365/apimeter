package controller

import (
	"errors"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Multipart assets and batch manifests select channels by their declared
// operation and token routing group. GET/DELETE use stored ownership instead.
func selectSandResourceChannel(c *gin.Context, modelName string, accepts func(*model.Channel) bool, additional ...string) (*model.Channel, error) {
	query := model.DB.WithContext(c.Request.Context()).Where("type = ? AND status = ?", constant.ChannelTypeConfigurable, common.ChannelStatusEnabled)
	if v, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); ok {
		id, err := parseSpecificChannelID(v)
		if err != nil {
			return nil, err
		}
		query = query.Where("id = ?", id)
	}
	var channels []model.Channel
	if err := query.Order("COALESCE(priority, 0) DESC, id ASC").Find(&channels).Error; err != nil {
		return nil, err
	}
	for _, group := range service.ResourceRoutingGroups(c) {
		for i := range channels {
			ch := &channels[i]
			if ch.Scope == model.ChannelScopeUserOwned || !slices.Contains(ch.GetGroups(), group) || !accepts(ch) || !configurableResourceChannelAbilityEnabled(ch, group, modelName) {
				continue
			}
			allModels := true
			for _, name := range additional {
				if !configurableResourceChannelAbilityEnabled(ch, group, name) {
					allModels = false
					break
				}
			}
			if !allModels {
				continue
			}
			service.SetResourceRoutingGroup(c, group)
			return ch, nil
		}
	}
	return nil, errors.New("no enabled Sand channel supports the requested operation, model and token group")
}
